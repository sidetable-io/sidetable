// Command sidetable exports a Google Cloud inventory (projects, VMs, disks and
// buckets) to Excel or CSV, in the spirit of RVTools for VMware.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/xuri/excelize/v2"

	"github.com/sidetable-io/sidetable/internal/auth"
	"github.com/sidetable-io/sidetable/internal/gcp"
	"github.com/sidetable-io/sidetable/internal/report"
	"github.com/sidetable-io/sidetable/internal/sheet"
)

// endpointOverrides lets tests point the client at a fake API server.
var endpointOverrides map[string]string

// version is set at build time with -ldflags "-X main.version=v1.2.3".
var version = "dev"

const usageText = `sidetable - export your Google Cloud inventory to Excel or CSV

Usage:
  sidetable [flags]

Examples:
  # Everything you can see, into a new workbook
  sidetable

  # One organization, refreshing a workbook you already annotate by hand
  sidetable --org 123456789012 --update inventory.xlsx

  # Two projects, VMs and buckets only, as CSV
  sidetable --projects proj-a,proj-b --only vms,buckets --csv ./out

Sign in first with:  gcloud auth application-default login
sidetable only reads. It sends GET requests and never changes your resources.

Flags:
`

type config struct {
	org, folder, projects, query string
	only                         string
	out, update, csvDir          string
	onDelete                     string
	concurrency                  int
	noBucketSize, noBucketIAM    bool
	quotaProject                 string
	showVersion                  bool
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	var cfg config
	fs := flag.NewFlagSet("sidetable", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usageText)
		fs.PrintDefaults()
	}
	fs.StringVar(&cfg.org, "org", "", "organization ID: scan every project in the organization, including sub-folders")
	fs.StringVar(&cfg.folder, "folder", "", "folder ID: scan every project in the folder, including sub-folders")
	fs.StringVar(&cfg.projects, "projects", "", "comma-separated project IDs to scan")
	fs.StringVar(&cfg.query, "query", "", `Resource Manager filter for projects, e.g. "labels.env:prod"`)
	fs.StringVar(&cfg.only, "only", "", "comma-separated subset of: projects, vms, disks, buckets (default all)")
	fs.StringVar(&cfg.out, "out", "", "xlsx file to write (default sidetable-inventory-YYYY-MM-DD.xlsx, or the --update file)")
	fs.StringVar(&cfg.update, "update", "", "existing xlsx to refresh; your own columns and sheets are kept")
	fs.StringVar(&cfg.csvDir, "csv", "", "also write one CSV per sheet into this directory")
	fs.StringVar(&cfg.onDelete, "on-delete", sheet.OnDeleteMove,
		"rows for resources that no longer exist: move (to a 'Deleted ...' sheet), mark, or keep")
	fs.IntVar(&cfg.concurrency, "concurrency", 8, "projects scanned in parallel")
	fs.BoolVar(&cfg.noBucketSize, "no-bucket-size", false, "skip bucket sizes (read from Cloud Monitoring)")
	fs.BoolVar(&cfg.noBucketIAM, "no-bucket-iam", false, "skip checking bucket IAM policies for public access")
	fs.StringVar(&cfg.quotaProject, "quota-project", "", "project to bill API quota to (needed by some user accounts)")
	fs.BoolVar(&cfg.showVersion, "version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if cfg.showVersion {
		fmt.Fprintln(stdout, "sidetable", version)
		return nil
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q (see sidetable --help)", fs.Arg(0))
	}

	kinds, err := parseKinds(cfg.only)
	if err != nil {
		return err
	}
	switch cfg.onDelete {
	case sheet.OnDeleteMove, sheet.OnDeleteMark, sheet.OnDeleteKeep:
	default:
		return fmt.Errorf("--on-delete must be move, mark or keep")
	}
	scope := gcp.Scope{Organization: cfg.org, Folder: cfg.folder, Query: cfg.query, Projects: splitList(cfg.projects)}
	n := 0
	for _, set := range []bool{scope.Organization != "", scope.Folder != "", len(scope.Projects) > 0} {
		if set {
			n++
		}
	}
	if n > 1 {
		return errors.New("use only one of --org, --folder and --projects")
	}

	now := time.Now()
	writeXLSX := cfg.update != "" || cfg.out != "" || cfg.csvDir == ""
	outPath := cfg.out
	if outPath == "" {
		if cfg.update != "" {
			outPath = cfg.update
		} else {
			outPath = "sidetable-inventory-" + now.Format("2006-01-02") + ".xlsx"
		}
	}
	if writeXLSX {
		if cfg.update != "" {
			if _, err := os.Stat(cfg.update); err != nil {
				return fmt.Errorf("--update file: %w", err)
			}
		} else if _, err := os.Stat(outPath); err == nil {
			return fmt.Errorf("%s already exists; use --update %s to refresh it, or --out to pick another name", outPath, outPath)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	httpClient := &http.Client{Timeout: 2 * time.Minute}
	tokens, err := auth.Find(ctx, httpClient)
	if err != nil {
		return err
	}
	if cfg.quotaProject != "" {
		tokens.QuotaProject = cfg.quotaProject
	}
	if _, err := tokens.Token(ctx); err != nil {
		return fmt.Errorf("signing in with %s: %w", tokens.Description, err)
	}
	fmt.Fprintf(stderr, "Credentials: %s\n", tokens.Description)
	fmt.Fprintf(stderr, "Scope:       %s\n", scope.Describe())

	client := &gcp.Client{HTTP: httpClient, Tokens: tokens, UserAgent: "sidetable-cli/" + version, Endpoints: endpointOverrides}
	start := time.Now()
	var progressMu sync.Mutex
	lastPrint := time.Time{}
	res, err := gcp.Collect(ctx, client, gcp.Options{
		Scope:       scope,
		Kinds:       kinds,
		Concurrency: cfg.concurrency,
		BucketSize:  !cfg.noBucketSize,
		BucketIAM:   !cfg.noBucketIAM,
		Progress: func(done, total int, project string) {
			progressMu.Lock()
			defer progressMu.Unlock()
			if done == total || time.Since(lastPrint) > 2*time.Second {
				fmt.Fprintf(stderr, "Scanned %d/%d projects\n", done, total)
				lastPrint = time.Now()
			}
		},
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "Found %d projects, %d VMs, %d disks, %d buckets in %s\n",
		len(res.Projects), len(res.Instances), len(res.Disks), len(res.Buckets),
		time.Since(start).Round(time.Second))

	tables := report.Build(res, kinds, now)

	if cfg.csvDir != "" {
		paths, err := sheet.WriteCSV(cfg.csvDir, tables)
		if err != nil {
			return err
		}
		for _, p := range paths {
			fmt.Fprintln(stdout, "Wrote", p)
		}
	}

	if writeXLSX {
		var f *excelize.File
		if cfg.update != "" {
			if f, err = excelize.OpenFile(cfg.update); err != nil {
				return fmt.Errorf("opening %s: %w", cfg.update, err)
			}
		} else {
			f = excelize.NewFile()
		}
		defer f.Close()

		summary := report.Summary(res, kinds, version, tokens.Description, now)
		wr, err := sheet.Write(f, tables, summary, sheet.Options{OnDelete: cfg.onDelete, Now: now})
		if err != nil {
			return err
		}
		if cfg.update != "" && sameFile(cfg.update, outPath) {
			backup := strings.TrimSuffix(outPath, filepath.Ext(outPath)) + ".backup-" + now.Format("20060102-150405") + filepath.Ext(outPath)
			if err := copyFile(cfg.update, backup); err != nil {
				return fmt.Errorf("backing up %s: %w", cfg.update, err)
			}
			fmt.Fprintln(stderr, "Backup:", backup)
		}
		if err := f.SaveAs(outPath); err != nil {
			return fmt.Errorf("saving %s (is it open in Excel?): %w", outPath, err)
		}
		printResult(stdout, wr)
		fmt.Fprintln(stdout, "Wrote", outPath)
	}

	if len(res.Issues) > 0 {
		fmt.Fprintf(stderr, "\n%d warning(s), also listed on the Summary sheet:\n", len(res.Issues))
		for i, is := range res.Issues {
			if i == 10 {
				fmt.Fprintf(stderr, "  ... and %d more\n", len(res.Issues)-10)
				break
			}
			fmt.Fprintf(stderr, "  %s (%s): %s\n", is.Project, is.Kind, is.Err)
		}
	}
	return nil
}

func printResult(w io.Writer, r *sheet.Result) {
	for _, s := range r.Sheets {
		if s.Created {
			fmt.Fprintf(w, "  %-10s new sheet, %d rows\n", s.Sheet, s.Rows)
			continue
		}
		fmt.Fprintf(w, "  %-10s %d rows: %d added, %d updated, %d deleted", s.Sheet, s.Rows, s.Added, s.Updated, s.Deleted)
		if s.Duplicates > 0 {
			fmt.Fprintf(w, ", %d duplicate row(s) kept", s.Duplicates)
		}
		if s.Stale > 0 {
			fmt.Fprintf(w, ", %d not checked this run (kept)", s.Stale)
		}
		if len(s.NewColumns) > 0 {
			fmt.Fprintf(w, "; new columns: %s", strings.Join(s.NewColumns, ", "))
		}
		fmt.Fprintln(w)
	}
	for _, warn := range r.Warnings {
		fmt.Fprintln(w, "  note:", warn)
	}
}

func parseKinds(s string) (map[string]bool, error) {
	kinds := map[string]bool{}
	if strings.TrimSpace(s) == "" {
		for _, k := range gcp.AllKinds {
			kinds[k] = true
		}
		return kinds, nil
	}
	valid := map[string]bool{}
	for _, k := range gcp.AllKinds {
		valid[k] = true
	}
	for _, k := range splitList(s) {
		k = strings.ToLower(k)
		if !valid[k] {
			return nil, fmt.Errorf("--only: unknown resource %q (valid: %s)", k, strings.Join(gcp.AllKinds, ", "))
		}
		kinds[k] = true
	}
	return kinds, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func sameFile(a, b string) bool {
	aa, err1 := filepath.Abs(a)
	bb, err2 := filepath.Abs(b)
	return err1 == nil && err2 == nil && aa == bb
}

func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o644)
}
