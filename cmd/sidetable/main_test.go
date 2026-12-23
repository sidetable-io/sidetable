package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"

	"github.com/sidetable-io/sidetable/internal/gcptest"
)

func baseFixture() *gcptest.Fixture {
	return &gcptest.Fixture{
		PageSize: 2, // force paging everywhere
		Folders:  map[string]string{"folders/10": "Production"},
		Projects: []gcptest.Project{
			{ID: "app-prod", Name: "App Prod", Number: "111111111111", Parent: "folders/10",
				Labels: map[string]string{"env": "prod", "team": "rnd"}},
			{ID: "data-lake", Name: "Data Lake", Number: "222222222222", Labels: map[string]string{"env": "prod"}},
			{ID: "sandbox", Name: "Sandbox", Number: "333333333333"},
		},
		VMs: map[string][]gcptest.VM{
			"app-prod": {
				{Name: "web-1", Zone: "me-west1-a", MachineType: "e2-standard-2", Status: "RUNNING", ExternalIP: "34.1.2.3", DiskGB: 20},
				{Name: "web-2", Zone: "me-west1-b", MachineType: "e2-standard-2", Status: "RUNNING", DiskGB: 20},
				{Name: "db-1", Zone: "me-west1-a", MachineType: "n2-highmem-4", Status: "RUNNING", DiskGB: 200},
				{Name: "batch", Zone: "me-west1-a", MachineType: "custom-6-24576", Status: "TERMINATED", DiskGB: 50},
			},
		},
		Disks: map[string][]gcptest.Disk{
			"app-prod": {{Name: "old-data", Zone: "me-west1-a", SizeGB: 500}},
		},
		Buckets: map[string][]gcptest.Bucket{
			"app-prod":  {{Name: "app-assets", Location: "ME-WEST1", Class: "STANDARD", Bytes: 5 << 30, Objects: 1200, Public: true}},
			"data-lake": {{Name: "lake-raw", Location: "EU", Class: "NEARLINE", Bytes: 1.5 * (1 << 40), Objects: 900000, Labels: map[string]string{"owner": "data"}}, {Name: "lake-empty", Location: "EU", Class: "STANDARD"}},
			"sandbox":   {{Name: "sandbox-tmp", Location: "US", Class: "STANDARD", Bytes: 1 << 20, Objects: 3}},
		},
		ComputeDisabled: map[string]bool{"data-lake": true, "sandbox": true},
	}
}

func runCLI(t *testing.T, srv *gcptest.Server, args ...string) string {
	t.Helper()
	t.Setenv("GOOGLE_OAUTH_ACCESS_TOKEN", "test-token")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	endpointOverrides = srv.Endpoints()
	defer func() { endpointOverrides = nil }()
	var out, errOut bytes.Buffer
	if err := run(args, &out, &errOut); err != nil {
		t.Fatalf("run %v: %v\nstderr:\n%s", args, err, errOut.String())
	}
	return out.String() + errOut.String()
}

func rowsOf(t *testing.T, f *excelize.File, sheet string) [][]string {
	t.Helper()
	rows, err := f.GetRows(sheet)
	if err != nil {
		t.Fatalf("sheet %s: %v", sheet, err)
	}
	return rows
}

// find returns the row whose column `col` (by header) equals val, plus a getter.
func find(t *testing.T, rows [][]string, col, val string) (map[string]string, bool) {
	t.Helper()
	idx := -1
	for i, h := range rows[0] {
		if h == col {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatalf("no column %q in %v", col, rows[0])
	}
	for _, r := range rows[1:] {
		if idx < len(r) && r[idx] == val {
			m := map[string]string{}
			for i, h := range rows[0] {
				if i < len(r) {
					m[h] = r[i]
				}
			}
			return m, true
		}
	}
	return nil, false
}

func TestExportAndRefresh(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "inv.xlsx")
	srv := gcptest.New(baseFixture())
	defer srv.Close()

	// Run 1: new workbook.
	out := runCLI(t, srv, "--out", path, "--csv", filepath.Join(dir, "csv"))
	if !strings.Contains(out, "Found 3 projects, 4 VMs, 5 disks, 4 buckets") {
		t.Fatalf("unexpected output:\n%s", out)
	}
	if m := srv.Methods(); len(m) != 1 || m["GET"] == 0 {
		t.Fatalf("only GET requests expected, got %v", m)
	}

	f, err := excelize.OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Summary", "Projects", "VMs", "Disks", "Buckets", "Sync Log"}
	if got := f.GetSheetList(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("sheets = %v, want %v", got, want)
	}
	vms := rowsOf(t, f, "VMs")
	db, _ := find(t, vms, "Name", "db-1")
	if db["vCPUs"] != "4" || db["Memory (GB)"] != "32.00" || db["OS (license)"] != "ubuntu-2204-lts" {
		t.Errorf("db-1 = %v", db)
	}
	batch, _ := find(t, vms, "Name", "batch")
	if batch["vCPUs"] != "6" || batch["Memory (GB)"] != "24.00" {
		t.Errorf("custom machine type not resolved: %v", batch)
	}
	buckets := rowsOf(t, f, "Buckets")
	raw, _ := find(t, buckets, "Bucket Name", "lake-raw")
	if raw["Size (GiB)"] != "1,536.00" || raw["label:owner"] != "data" || raw["Public"] != "No" {
		t.Errorf("lake-raw = %v", raw)
	}
	assets, _ := find(t, buckets, "Bucket Name", "app-assets")
	if assets["Public"] != "Yes" {
		t.Errorf("app-assets should be public: %v", assets)
	}
	disks := rowsOf(t, f, "Disks")
	old, _ := find(t, disks, "Name", "old-data")
	if old["In Use"] != "No" {
		t.Errorf("old-data should be unattached: %v", old)
	}
	projects := rowsOf(t, f, "Projects")
	app, _ := find(t, projects, "Project ID", "app-prod")
	if app["Folder Path"] != "example.org / Production" || app["VMs"] != "4" || app["Running VMs"] != "3" || app["label:team"] != "rnd" {
		t.Errorf("app-prod = %v", app)
	}
	lake, _ := find(t, projects, "Project ID", "data-lake")
	if lake["VMs"] != "0" {
		t.Errorf("compute disabled should mean 0 VMs, got %v", lake)
	}

	// A person annotates the workbook: fills the Owner column, adds a column.
	setByKey(t, f, "VMs", "Name", "web-2", "Owner", "דנה")
	setByKey(t, f, "VMs", "Name", "db-1", "Owner", "Yossi")
	addColumn(t, f, "VMs", "Cost Center", map[string]string{"db-1": "CC-42", "web-2": "CC-7"})
	setByKey(t, f, "Buckets", "Bucket Name", "sandbox-tmp", "Description", "temp files")
	if err := f.Save(); err != nil {
		t.Fatal(err)
	}
	f.Close()

	// Run 2: the cloud changed.
	fx := baseFixture()
	fx.VMs["app-prod"] = []gcptest.VM{
		fx.VMs["app-prod"][0],
		{Name: "db-1", Zone: "me-west1-a", MachineType: "n2-highmem-8", Status: "TERMINATED", DiskGB: 200}, // resized + stopped
		fx.VMs["app-prod"][3],
		{Name: "web-3", Zone: "me-west1-c", MachineType: "e2-medium", Status: "RUNNING", DiskGB: 10}, // new
	} // web-2 deleted
	fx.Buckets["app-prod"] = nil                    // app-assets deleted
	fx.Forbidden = map[string]bool{"sandbox": true} // can't read sandbox this time
	srv.SetFixture(fx)

	out = runCLI(t, srv, "--update", path)
	if !strings.Contains(out, "VMs        4 rows: 1 added, 1 updated, 1 deleted") {
		t.Errorf("unexpected VM stats:\n%s", out)
	}
	if !strings.Contains(out, "1 not checked this run (kept)") {
		t.Errorf("sandbox bucket should be kept as not checked:\n%s", out)
	}
	backups, _ := filepath.Glob(filepath.Join(dir, "inv.backup-*.xlsx"))
	if len(backups) != 1 {
		t.Errorf("expected one backup, got %v", backups)
	}

	f, err = excelize.OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	vms = rowsOf(t, f, "VMs")
	db, _ = find(t, vms, "Name", "db-1")
	if db["Owner"] != "Yossi" || db["Cost Center"] != "CC-42" {
		t.Errorf("user columns lost on db-1: %v", db)
	}
	if db["Machine Type"] != "n2-highmem-8" || db["Status"] != "TERMINATED" || db["vCPUs"] != "8" {
		t.Errorf("db-1 not refreshed: %v", db)
	}
	if _, ok := find(t, vms, "Name", "web-2"); ok {
		t.Errorf("web-2 should have moved to Deleted VMs")
	}
	web3, ok := find(t, vms, "Name", "web-3")
	if !ok || web3["First Seen"] == "" || web3["Owner"] != "" {
		t.Errorf("web-3 not added correctly: %v", web3)
	}
	gone := rowsOf(t, f, "Deleted VMs")
	w2, ok := find(t, gone, "Name", "web-2")
	if !ok || w2["Owner"] != "דנה" || w2["Cost Center"] != "CC-7" || w2["Deleted On"] == "" {
		t.Errorf("Deleted VMs row = %v", w2)
	}
	buckets = rowsOf(t, f, "Buckets")
	if _, ok := find(t, buckets, "Bucket Name", "app-assets"); ok {
		t.Errorf("app-assets should be deleted")
	}
	tmp, ok := find(t, buckets, "Bucket Name", "sandbox-tmp")
	if !ok || tmp["Description"] != "temp files" {
		t.Errorf("sandbox-tmp must be kept (project unreadable this run): %v", tmp)
	}
	log := rowsOf(t, f, "Sync Log")
	var sawChange bool
	for _, r := range log {
		if len(r) >= 7 && r[2] == "Changed" && r[4] == "Machine Type" && r[5] == "n2-highmem-4" && r[6] == "n2-highmem-8" {
			sawChange = true
		}
	}
	if !sawChange {
		t.Errorf("Sync Log missing machine type change: %v", log)
	}
	f.Close()

	// Run 3: nothing changed, nothing should be reported.
	out = runCLI(t, srv, "--update", path)
	for _, s := range []string{"Projects", "VMs", "Disks", "Buckets"} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %s in output", s)
		}
	}
	if strings.Contains(out, "1 added") || strings.Contains(out, "1 deleted") || strings.Contains(out, "1 updated") {
		t.Errorf("third run should be a no-op:\n%s", out)
	}
}

// TestHandMadeWorkbook updates a workbook laid out the way people build these
// by hand: different header spellings, label columns, headerless data, and an
// existing "Deleted Projects" sheet.
func TestHandMadeWorkbook(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "finops.xlsx")
	f := excelize.NewFile()
	_ = f.SetSheetName("Sheet1", "Projects")
	_ = f.SetSheetRow("Projects", "A1", &[]any{"PROJECT_ID", "PROJECT_NAME", "DESCRIPTION", "LABEL:\nenv", "REMARKS"})
	_ = f.SetSheetRow("Projects", "A2", &[]any{"app-prod", "App Prod", "אפליקציה ראשית", "staging", ""})
	_ = f.SetSheetRow("Projects", "A3", &[]any{"old-proj", "Old", "ישן", "", "to delete"})
	_ = f.SetSheetRow("Projects", "A4", &[]any{"", "", "a note row with no project", "", ""})
	_ = f.SetSheetRow("Projects", "A5", &[]any{"app-prod", "copy", "duplicate by mistake", "", ""})
	_, _ = f.NewSheet("VM's")
	_ = f.SetSheetRow("VM's", "A1", &[]any{"Project", "Name", "Monitoring", "Machine_Type", "Status", "Description"})
	_ = f.SetSheetRow("VM's", "A2", &[]any{"app-prod", "db-1", "x", "n2-highmem-2", "RUNNING", "main database"})
	_, _ = f.NewSheet("Buckets")
	_ = f.SetSheetRow("Buckets", "A1", &[]any{"Project ID", "Bucket Name", "Size (GB)", "Description", "Project Labels"})
	_ = f.SetSheetRow("Buckets", "A2", &[]any{"app-prod", "app-assets", 1.5, "static files", "env:prod", " team:rnd"})
	_, _ = f.NewSheet("Deleted Projects")
	_ = f.SetSheetRow("Deleted Projects", "A1", &[]any{"PROJECT_ID", "PROJECT_NAME", "DESCRIPTION", "REMARKS"})
	_ = f.SetSheetRow("Deleted Projects", "A2", &[]any{"gone-1", "Gone", "נמחק", "נמחק"})
	if err := f.SaveAs(path); err != nil {
		t.Fatal(err)
	}

	srv := gcptest.New(baseFixture())
	defer srv.Close()
	out := runCLI(t, srv, "--update", path, "--only", "projects,vms,buckets")
	if !strings.Contains(out, `sheet "VM's": matching rows on Project ID + Name only`) {
		t.Errorf("expected reduced-key note:\n%s", out)
	}

	f, err := excelize.OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	projects := rowsOf(t, f, "Projects")
	if projects[0][0] != "PROJECT_ID" || projects[0][3] != "LABEL:\nenv" {
		t.Errorf("existing headers were renamed: %v", projects[0])
	}
	app, _ := find(t, projects, "PROJECT_ID", "app-prod")
	if app["DESCRIPTION"] != "אפליקציה ראשית" || app["LABEL:\nenv"] != "prod" || app["Folder Path"] == "" {
		t.Errorf("app-prod = %v", app)
	}
	if _, ok := find(t, projects, "PROJECT_ID", "old-proj"); ok {
		t.Errorf("old-proj should be moved to Deleted Projects")
	}
	if _, ok := find(t, projects, "DESCRIPTION", "duplicate by mistake"); !ok || !strings.Contains(out, "duplicate row for app-prod") {
		t.Errorf("duplicate row must be kept and reported:\n%s", out)
	}
	if _, ok := find(t, projects, "DESCRIPTION", "a note row with no project"); !ok {
		t.Errorf("row without a key must be kept")
	}
	deleted := rowsOf(t, f, "Deleted Projects")
	op, ok := find(t, deleted, "PROJECT_ID", "old-proj")
	if !ok || op["DESCRIPTION"] != "ישן" || op["REMARKS"] != "to delete" || op["Deleted On"] == "" {
		t.Errorf("Deleted Projects row = %v (sheet %v)", op, deleted)
	}
	if g, _ := find(t, deleted, "PROJECT_ID", "gone-1"); g["DESCRIPTION"] != "נמחק" {
		t.Errorf("existing deleted row damaged: %v", g)
	}

	vms := rowsOf(t, f, "VM's")
	header := strings.Join(vms[0], "|")
	if strings.Count(header, "Machine") != 1 || strings.Count(header, "Project") != 1 {
		t.Errorf("columns duplicated instead of matched: %v", vms[0])
	}
	db, _ := find(t, vms, "Name", "db-1")
	if db["Machine_Type"] != "n2-highmem-4" || db["Monitoring"] != "x" || db["Description"] != "main database" || db["Zone"] != "me-west1-a" {
		t.Errorf("db-1 = %v", db)
	}

	buckets := rowsOf(t, f, "Buckets")
	assets, _ := find(t, buckets, "Bucket Name", "app-assets")
	if assets["Size (GB)"] != "5" || assets["Description"] != "static files" || assets["Project Labels"] != "env:prod" {
		t.Errorf("app-assets = %v", assets)
	}
	if len(buckets[1]) < 6 || buckets[1][5] != " team:rnd" {
		t.Errorf("headerless column overwritten: %v", buckets[1])
	}
}

func setByKey(t *testing.T, f *excelize.File, sheet, keyCol, key, col, val string) {
	t.Helper()
	rows := rowsOf(t, f, sheet)
	ki, ci := -1, -1
	for i, h := range rows[0] {
		if h == keyCol {
			ki = i
		}
		if h == col {
			ci = i
		}
	}
	for r, row := range rows {
		if ki < len(row) && row[ki] == key {
			cell, _ := excelize.CoordinatesToCellName(ci+1, r+1)
			_ = f.SetCellStr(sheet, cell, val)
			return
		}
	}
	t.Fatalf("%s: no row %s=%s", sheet, keyCol, key)
}

func addColumn(t *testing.T, f *excelize.File, sheet, header string, byName map[string]string) {
	t.Helper()
	rows := rowsOf(t, f, sheet)
	col := len(rows[0]) + 1
	cell, _ := excelize.CoordinatesToCellName(col, 1)
	_ = f.SetCellStr(sheet, cell, header)
	for name, v := range byName {
		setByKey(t, f, sheet, "Name", name, header, v)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
