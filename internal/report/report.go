// Package report turns collected Google Cloud resources into inventory tables.
package report

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sidetable-io/sidetable/internal/gcp"
	"github.com/sidetable-io/sidetable/internal/inventory"
)

const firstSeen = "First Seen"

// Build returns one table per collected kind, in sheet order.
func Build(res *gcp.Result, kinds map[string]bool, now time.Time) []*inventory.Table {
	today := now.Format("2006-01-02")
	var tables []*inventory.Table
	if kinds[gcp.KindProjects] {
		tables = append(tables, projectsTable(res, kinds, today))
	}
	if kinds[gcp.KindVMs] {
		tables = append(tables, vmsTable(res, today))
	}
	if kinds[gcp.KindDisks] {
		tables = append(tables, disksTable(res, today))
	}
	if kinds[gcp.KindBuckets] {
		tables = append(tables, bucketsTable(res, today))
	}
	for _, t := range tables {
		t.AddLabelColumns()
		t.Columns = append(t.Columns, inventory.Column{Header: firstSeen, InsertOnly: true, Width: 12})
	}
	return tables
}

func col(h string, kind inventory.Kind, width float64, aliases ...string) inventory.Column {
	return inventory.Column{Header: h, Kind: kind, Width: width, Aliases: aliases}
}

func tracked(c inventory.Column) inventory.Column {
	c.Track = true
	return c
}

func labels(r inventory.Row, l map[string]string) {
	for k, v := range l {
		r[inventory.LabelPrefix+k] = v
	}
}

// date trims RFC 3339 timestamps to "2006-01-02 15:04" (UTC).
func date(ts string) any {
	if ts == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ts
	}
	return t.UTC().Format("2006-01-02 15:04")
}

func yesNo(b bool) string {
	if b {
		return "Yes"
	}
	return "No"
}

// scannedIn returns a CanDelete function: a missing row is deleted only if
// its project was fully scanned for kind.
func scannedIn(res *gcp.Result, kind string) func(map[string]string) bool {
	return func(existing map[string]string) bool {
		return res.Scanned[kind][strings.TrimSpace(existing["Project ID"])]
	}
}

func projectsTable(res *gcp.Result, kinds map[string]bool, today string) *inventory.Table {
	t := &inventory.Table{
		Sheet: "Projects",
		Key:   []string{"Project ID"},
		Columns: []inventory.Column{
			col("Project ID", inventory.Text, 32),
			col("Project Name", inventory.Text, 28, "Display Name"),
			col("Project Number", inventory.Text, 15),
			tracked(col("Folder Path", inventory.Text, 30, "Parent")),
			col("Created", inventory.Text, 16),
			col("VMs", inventory.Integer, 7),
			col("Running VMs", inventory.Integer, 9),
			col("vCPUs", inventory.Integer, 7),
			col("Memory (GB)", inventory.Number, 10),
			col("Disks (GB)", inventory.Number, 10),
			col("Buckets", inventory.Integer, 8),
			col("Storage (GiB)", inventory.Number, 12),
		},
		UserColumns: []string{"Owner", "Description"},
	}

	type agg struct {
		vms, running, vcpu, buckets int64
		memGB, diskGB, storGiB      float64
	}
	sums := map[string]*agg{}
	get := func(p string) *agg {
		if sums[p] == nil {
			sums[p] = &agg{}
		}
		return sums[p]
	}
	for _, in := range res.Instances {
		a := get(in.Project)
		a.vms++
		if in.Status == "RUNNING" {
			a.running++
		}
		a.vcpu += in.VCPUs
		a.memGB += float64(in.MemoryMB) / 1024
	}
	for _, d := range res.Disks {
		get(d.Project).diskGB += float64(d.SizeGB)
	}
	for _, b := range res.Buckets {
		a := get(b.Project)
		a.buckets++
		a.storGiB += b.SizeBytes / (1 << 30)
	}

	for _, p := range res.Projects {
		r := inventory.Row{
			"Project ID":     p.ID,
			"Project Name":   p.Name,
			"Project Number": p.Number,
			"Folder Path":    p.ParentPath,
			"Created":        date(p.CreateTime),
			firstSeen:        today,
		}
		a := get(p.ID)
		if kinds[gcp.KindVMs] && res.Scanned[gcp.KindVMs][p.ID] {
			r["VMs"], r["Running VMs"], r["vCPUs"], r["Memory (GB)"] = a.vms, a.running, a.vcpu, a.memGB
		}
		if kinds[gcp.KindDisks] && res.Scanned[gcp.KindDisks][p.ID] {
			r["Disks (GB)"] = a.diskGB
		}
		if kinds[gcp.KindBuckets] && res.Scanned[gcp.KindBuckets][p.ID] {
			r["Buckets"] = a.buckets
			r["Storage (GiB)"] = a.storGiB
		}
		labels(r, p.Labels)
		t.Rows = append(t.Rows, r)
	}

	explicit := map[string]bool{}
	for _, id := range res.Scope.Projects {
		explicit[strings.ToLower(id)] = true
	}
	t.CanDelete = func(existing map[string]string) bool {
		if !res.ProjectListComplete {
			return false
		}
		if len(explicit) > 0 {
			return explicit[strings.ToLower(strings.TrimSpace(existing["Project ID"]))]
		}
		return true
	}
	return t
}

func vmsTable(res *gcp.Result, today string) *inventory.Table {
	t := &inventory.Table{
		Sheet:        "VMs",
		SheetAliases: []string{"VM's", "VM", "Instances", "Virtual Machines"},
		Key:          []string{"Project ID", "Zone", "Name"},
		Columns: []inventory.Column{
			col("Project ID", inventory.Text, 28, "Project"),
			col("Name", inventory.Text, 28, "VM Name", "Instance Name"),
			col("Zone", inventory.Text, 16),
			tracked(col("Status", inventory.Text, 11)),
			tracked(col("Machine Type", inventory.Text, 16)),
			col("vCPUs", inventory.Integer, 7),
			col("Memory (GB)", inventory.Number, 10),
			col("OS (license)", inventory.Text, 22, "OS"),
			col("Internal IP", inventory.Text, 15),
			tracked(col("External IP", inventory.Text, 15)),
			col("Network", inventory.Text, 16),
			col("Disks", inventory.Integer, 6),
			col("Disk Total (GB)", inventory.Number, 11),
			tracked(col("Provisioning", inventory.Text, 12)),
			col("Service Account", inventory.Text, 30),
			col("Created", inventory.Text, 16),
			col("Last Started", inventory.Text, 16),
			col("GCP Description", inventory.Text, 24),
			col("Instance ID", inventory.Text, 21),
		},
		UserColumns: []string{"Owner", "Description"},
		CanDelete:   scannedIn(res, gcp.KindVMs),
	}
	for _, in := range res.Instances {
		r := inventory.Row{
			"Project ID":      in.Project,
			"Name":            in.Name,
			"Zone":            in.Zone,
			"Status":          in.Status,
			"Machine Type":    in.MachineType,
			"OS (license)":    in.OS,
			"Internal IP":     strings.Join(in.InternalIPs, ", "),
			"External IP":     strings.Join(in.ExternalIPs, ", "),
			"Network":         strings.Join(in.Networks, ", "),
			"Disks":           in.DiskCount,
			"Disk Total (GB)": float64(in.DiskTotalGB),
			"Provisioning":    in.Provisioning,
			"Service Account": strings.Join(in.ServiceAccounts, ", "),
			"Created":         date(in.Created),
			"Last Started":    date(in.LastStarted),
			"GCP Description": in.Description,
			"Instance ID":     in.ID,
			firstSeen:         today,
		}
		if in.VCPUs > 0 {
			r["vCPUs"] = in.VCPUs
			r["Memory (GB)"] = float64(in.MemoryMB) / 1024
		}
		labels(r, in.Labels)
		t.Rows = append(t.Rows, r)
	}
	return t
}

func disksTable(res *gcp.Result, today string) *inventory.Table {
	t := &inventory.Table{
		Sheet: "Disks",
		Key:   []string{"Project ID", "Location", "Name"},
		Columns: []inventory.Column{
			col("Project ID", inventory.Text, 28, "Project"),
			col("Name", inventory.Text, 28, "Disk Name"),
			col("Location", inventory.Text, 16, "Zone"),
			tracked(col("Type", inventory.Text, 14)),
			tracked(col("Size (GB)", inventory.Number, 10)),
			col("Status", inventory.Text, 10),
			tracked(col("In Use", inventory.Text, 8)),
			tracked(col("Attached To", inventory.Text, 26)),
			col("Source Image", inventory.Text, 26),
			col("Created", inventory.Text, 16),
			col("Last Attached", inventory.Text, 16),
			col("Last Detached", inventory.Text, 16),
			col("Disk ID", inventory.Text, 21),
		},
		UserColumns: []string{"Description"},
		CanDelete:   scannedIn(res, gcp.KindDisks),
	}
	for _, d := range res.Disks {
		r := inventory.Row{
			"Project ID":    d.Project,
			"Name":          d.Name,
			"Location":      d.Location,
			"Type":          d.Type,
			"Size (GB)":     float64(d.SizeGB),
			"Status":        d.Status,
			"In Use":        yesNo(len(d.Users) > 0),
			"Attached To":   strings.Join(d.Users, ", "),
			"Source Image":  d.SourceImage,
			"Created":       date(d.Created),
			"Last Attached": date(d.LastAttached),
			"Last Detached": date(d.LastDetached),
			"Disk ID":       d.ID,
			firstSeen:       today,
		}
		labels(r, d.Labels)
		t.Rows = append(t.Rows, r)
	}
	return t
}

func bucketsTable(res *gcp.Result, today string) *inventory.Table {
	t := &inventory.Table{
		Sheet: "Buckets",
		Key:   []string{"Bucket Name"},
		Columns: []inventory.Column{
			col("Project ID", inventory.Text, 28, "Project"),
			col("Bucket Name", inventory.Text, 36, "Bucket", "Name"),
			tracked(col("Location", inventory.Text, 14)),
			col("Location Type", inventory.Text, 12),
			tracked(col("Storage Class", inventory.Text, 13)),
			col("Size (GiB)", inventory.Number, 11, "Size (GB)", "Size"),
			col("Objects", inventory.Integer, 11),
			tracked(col("Public", inventory.Text, 8)),
			col("Public Access Prevention", inventory.Text, 14),
			col("Uniform Access", inventory.Text, 9),
			tracked(col("Versioning", inventory.Text, 10)),
			col("Soft Delete (days)", inventory.Number, 10),
			col("Retention (days)", inventory.Number, 10),
			col("Lifecycle Rules", inventory.Integer, 9),
			col("Autoclass", inventory.Text, 9),
			col("Created", inventory.Text, 16),
			col("Metadata Updated", inventory.Text, 16),
		},
		UserColumns: []string{"Description", "Backup Required", "DR Required"},
		CanDelete:   scannedIn(res, gcp.KindBuckets),
	}
	for _, b := range res.Buckets {
		r := inventory.Row{
			"Project ID":               b.Project,
			"Bucket Name":              b.Name,
			"Location":                 b.Location,
			"Location Type":            b.LocationType,
			"Storage Class":            b.StorageClass,
			"Public Access Prevention": b.PublicAccessPrevention,
			"Uniform Access":           yesNo(b.UniformAccess),
			"Versioning":               yesNo(b.Versioning),
			"Soft Delete (days)":       b.SoftDeleteDays,
			"Retention (days)":         b.RetentionDays,
			"Lifecycle Rules":          b.LifecycleRules,
			"Autoclass":                yesNo(b.Autoclass),
			"Created":                  date(b.Created),
			"Metadata Updated":         date(b.Updated),
			firstSeen:                  today,
		}
		// nil means "unknown this run": an update leaves the old value alone.
		if b.HasMetrics {
			r["Size (GiB)"] = b.SizeBytes / (1 << 30)
			r["Objects"] = b.ObjectCount
		}
		if b.Public != "" {
			r["Public"] = b.Public
		}
		labels(r, b.Labels)
		t.Rows = append(t.Rows, r)
	}
	return t
}

// Summary returns headline numbers for the Summary sheet.
func Summary(res *gcp.Result, kinds map[string]bool, version, credentials string, now time.Time) []inventory.SummaryLine {
	s := []inventory.SummaryLine{
		line("Generated", now.Format("2006-01-02 15:04 MST")),
		line("Scope", res.Scope.Describe()),
		line("Credentials", credentials),
		line("Sidetable CLI version", version),
		line("", nil),
		line("Projects", len(res.Projects)),
	}
	if kinds[gcp.KindVMs] {
		var running, vcpu int64
		var mem float64
		for _, in := range res.Instances {
			if in.Status == "RUNNING" {
				running++
				vcpu += in.VCPUs
				mem += float64(in.MemoryMB) / 1024
			}
		}
		s = append(s,
			line("VMs", len(res.Instances)),
			line("Running VMs", running),
			line("vCPUs (running VMs)", vcpu),
			line("Memory GB (running VMs)", inventory.Round(mem)),
		)
	}
	if kinds[gcp.KindDisks] {
		var total, unattachedGB float64
		var unattached int
		for _, d := range res.Disks {
			total += float64(d.SizeGB)
			if len(d.Users) == 0 {
				unattached++
				unattachedGB += float64(d.SizeGB)
			}
		}
		s = append(s,
			line("Disks", len(res.Disks)),
			line("Disk capacity (GB)", total),
			line("Unattached disks", unattached),
			line("Unattached disk capacity (GB)", unattachedGB),
		)
	}
	if kinds[gcp.KindBuckets] {
		var bytes float64
		var public, empty int
		for _, b := range res.Buckets {
			bytes += b.SizeBytes
			if b.Public == "Yes" {
				public++
			}
			if b.HasMetrics && b.ObjectCount == 0 {
				empty++
			}
		}
		s = append(s,
			line("Buckets", len(res.Buckets)),
			line("Bucket storage (GiB)", inventory.Round(bytes/(1<<30))),
			line("Public buckets", public),
			line("Empty buckets", empty),
		)
	}

	var disabled []string
	for _, k := range gcp.AllKinds {
		if n := len(res.Disabled[k]); n > 0 && kinds[k] {
			disabled = append(disabled, fmt.Sprintf("%s: API not enabled in %d project(s)", k, n))
		}
	}
	sort.Strings(disabled)
	if len(disabled) > 0 || len(res.Issues) > 0 {
		s = append(s, line("", nil), line("Notes", nil))
		for _, d := range disabled {
			s = append(s, line("", d))
		}
		for _, is := range res.Issues {
			s = append(s, line(is.Project+" ("+is.Kind+")", is.Err))
		}
	}
	return s
}

func line(label string, value any) inventory.SummaryLine {
	return inventory.SummaryLine{Label: label, Value: value}
}
