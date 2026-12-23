// Package sheet writes inventory tables to Excel and CSV. When updating an
// existing workbook it refreshes the columns sidetable manages and leaves every
// other column (your notes, owners, statuses) untouched.
package sheet

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"

	"github.com/sidetable-io/sidetable/internal/inventory"
)

// Sheet names sidetable owns.
const (
	SummarySheet = "Summary"
	LogSheet     = "Sync Log"
	statusHeader = "Inventory Status"
	deletedOn    = "Deleted On"
)

// What to do with rows whose resource no longer exists.
const (
	OnDeleteMove = "move" // move the row to a "Deleted <sheet>" sheet
	OnDeleteMark = "mark" // keep the row, set "Inventory Status" to "Deleted <date>"
	OnDeleteKeep = "keep" // leave the row as it is (still logged)
)

// Options controls a write.
type Options struct {
	OnDelete string
	Now      time.Time
}

// Change is one line of the Sync Log.
type Change struct {
	Sheet, Action, Key, Field, Old, New string
}

// SheetStats counts what happened to one sheet.
type SheetStats struct {
	Sheet                                string
	Created                              bool
	Rows, Added, Updated, Deleted, Stale int
	Duplicates                           int
	NewColumns                           []string
}

// Result reports a write.
type Result struct {
	Sheets   []SheetStats
	Changes  []Change
	Warnings []string
}

type styles struct {
	header, userHeader, deletedHeader, number, integer int
}

func newStyles(f *excelize.File) (styles, error) {
	var s styles
	var err error
	mk := func(st *excelize.Style) int {
		if err != nil {
			return 0
		}
		var id int
		id, err = f.NewStyle(st)
		return id
	}
	headerFont := &excelize.Font{Bold: true, Color: "FFFFFF"}
	align := &excelize.Alignment{Vertical: "center", WrapText: true}
	s.header = mk(&excelize.Style{Font: headerFont, Alignment: align,
		Fill: excelize.Fill{Type: "pattern", Pattern: 1, Color: []string{"1F4E78"}}})
	s.userHeader = mk(&excelize.Style{Font: &excelize.Font{Bold: true}, Alignment: align,
		Fill: excelize.Fill{Type: "pattern", Pattern: 1, Color: []string{"FFE699"}}})
	s.deletedHeader = mk(&excelize.Style{Font: headerFont, Alignment: align,
		Fill: excelize.Fill{Type: "pattern", Pattern: 1, Color: []string{"7F7F7F"}}})
	numFmt := "#,##0.00"
	s.number = mk(&excelize.Style{CustomNumFmt: &numFmt})
	intFmt := "#,##0"
	s.integer = mk(&excelize.Style{CustomNumFmt: &intFmt})
	return s, err
}

// Write puts tables, the summary and the sync log into f. f may be a new
// workbook or one sidetable (or a person) created earlier.
func Write(f *excelize.File, tables []*inventory.Table, summary []inventory.SummaryLine, opt Options) (*Result, error) {
	if opt.Now.IsZero() {
		opt.Now = time.Now()
	}
	if opt.OnDelete == "" {
		opt.OnDelete = OnDeleteMove
	}
	st, err := newStyles(f)
	if err != nil {
		return nil, err
	}
	res := &Result{}
	w := &writer{f: f, st: st, opt: opt, res: res}

	fresh := isBlankNewFile(f)
	if fresh {
		if err := f.SetSheetName(f.GetSheetList()[0], SummarySheet); err != nil {
			return nil, err
		}
	}
	if err := w.summary(summary); err != nil {
		return nil, err
	}
	for _, t := range tables {
		if err := w.table(t); err != nil {
			return nil, fmt.Errorf("sheet %s: %w", t.Sheet, err)
		}
	}
	if err := w.log(); err != nil {
		return nil, err
	}
	if idx, err := f.GetSheetIndex(SummarySheet); err == nil && idx >= 0 && fresh {
		f.SetActiveSheet(idx)
	}
	return res, nil
}

func isBlankNewFile(f *excelize.File) bool {
	list := f.GetSheetList()
	if len(list) != 1 || list[0] != "Sheet1" {
		return false
	}
	rows, _ := f.GetRows("Sheet1")
	return len(rows) == 0
}

type writer struct {
	f   *excelize.File
	st  styles
	opt Options
	res *Result
}

// findSheet returns the existing sheet matching name or one of the aliases.
func (w *writer) findSheet(name string, aliases ...string) string {
	want := map[string]bool{inventory.NormalizeHeader(name): true}
	for _, a := range aliases {
		want[inventory.NormalizeHeader(a)] = true
	}
	for _, s := range w.f.GetSheetList() {
		if want[inventory.NormalizeHeader(s)] {
			return s
		}
	}
	return ""
}

func cellName(col, row int) string {
	n, _ := excelize.CoordinatesToCellName(col, row)
	return n
}

func colName(col int) string {
	n, _ := excelize.ColumnNumberToName(col)
	return n
}

// setValue writes v into a cell using the column's type. Strings stay
// strings even if they look numeric (project numbers, instance IDs).
func (w *writer) setValue(sheet string, col, row int, v any, kind inventory.Kind) error {
	cell := cellName(col, row)
	switch kind {
	case inventory.Number:
		if f, ok := toFloat(v); ok {
			return w.f.SetCellFloat(sheet, cell, inventory.Round(f), 2, 64)
		}
	case inventory.Integer:
		if f, ok := toFloat(v); ok {
			return w.f.SetCellInt(sheet, cell, int64(f))
		}
	}
	return w.f.SetCellStr(sheet, cell, inventory.Format(v))
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(x, 64)
		return f, err == nil
	}
	return 0, false
}

func (w *writer) table(t *inventory.Table) error {
	name := w.findSheet(t.Sheet, t.SheetAliases...)
	if name == "" {
		if _, err := w.f.NewSheet(t.Sheet); err != nil {
			return err
		}
		return w.writeNew(t.Sheet, t)
	}
	rows, err := w.f.GetRows(name, excelize.Options{RawCellValue: true})
	if err != nil {
		return err
	}
	if len(rows) == 0 || len(nonEmpty(rows[0])) == 0 {
		return w.writeNew(name, t)
	}
	return w.merge(name, t, rows)
}

func nonEmpty(xs []string) []string {
	var out []string
	for _, x := range xs {
		if strings.TrimSpace(x) != "" {
			out = append(out, x)
		}
	}
	return out
}

// writeNew fills an empty sheet.
func (w *writer) writeNew(sheet string, t *inventory.Table) error {
	f := w.f
	stats := SheetStats{Sheet: sheet, Created: true, Rows: len(t.Rows), Added: len(t.Rows)}
	ncols := len(t.Columns) + len(t.UserColumns)

	for i, c := range t.Columns {
		col := i + 1
		switch c.Kind {
		case inventory.Number:
			_ = f.SetColStyle(sheet, colName(col), w.st.number)
		case inventory.Integer:
			_ = f.SetColStyle(sheet, colName(col), w.st.integer)
		}
		width := c.Width
		if width == 0 {
			width = 14
		}
		_ = f.SetColWidth(sheet, colName(col), colName(col), width)
		_ = f.SetCellStr(sheet, cellName(col, 1), c.Header)
	}
	for i, h := range t.UserColumns {
		col := len(t.Columns) + i + 1
		_ = f.SetColWidth(sheet, colName(col), colName(col), 24)
		_ = f.SetCellStr(sheet, cellName(col, 1), h)
	}
	_ = f.SetCellStyle(sheet, "A1", cellName(len(t.Columns), 1), w.st.header)
	if len(t.UserColumns) > 0 {
		_ = f.SetCellStyle(sheet, cellName(len(t.Columns)+1, 1), cellName(ncols, 1), w.st.userHeader)
	}
	_ = f.SetRowHeight(sheet, 1, 30)

	for r, row := range t.Rows {
		for i, c := range t.Columns {
			if v, ok := row[c.Header]; ok && v != nil && inventory.Format(v) != "" {
				if err := w.setValue(sheet, i+1, r+2, v, c.Kind); err != nil {
					return err
				}
			}
		}
	}

	_ = f.SetPanes(sheet, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})
	last := len(t.Rows) + 1
	if err := f.AutoFilter(sheet, "A1:"+cellName(ncols, last), nil); err != nil {
		return err
	}
	w.res.Sheets = append(w.res.Sheets, stats)
	return nil
}

// colRef is a managed column's position in an existing sheet.
type colRef struct {
	col   inventory.Column
	index int  // 1-based column number
	added bool // the column was added in this run
}

// merge refreshes an existing sheet in place.
func (w *writer) merge(sheet string, t *inventory.Table, rows [][]string) error {
	f := w.f
	stats := SheetStats{Sheet: sheet}
	header := rows[0]

	// Widest used column, including columns that have data but no header.
	maxCol := 0
	for _, r := range rows {
		if len(r) > maxCol {
			maxCol = len(r)
		}
	}

	byHeader := map[string]int{}
	for i, h := range header {
		n := inventory.NormalizeHeader(h)
		if n == "" {
			continue
		}
		if _, dup := byHeader[n]; !dup {
			byHeader[n] = i + 1
		}
	}
	find := func(c inventory.Column) int {
		for _, h := range append([]string{c.Header}, c.Aliases...) {
			if i, ok := byHeader[inventory.NormalizeHeader(h)]; ok {
				return i
			}
		}
		return 0
	}

	refs := make([]colRef, len(t.Columns))
	byName := map[string]*colRef{}
	used := map[int]bool{}
	for i, c := range t.Columns {
		idx := find(c)
		if idx != 0 && used[idx] {
			idx = 0 // two of our columns resolved to one sheet column
		}
		refs[i] = colRef{col: c, index: idx}
		if idx != 0 {
			used[idx] = true
		}
	}
	for i := range refs {
		if refs[i].index == 0 {
			maxCol++
			refs[i].index = maxCol
			refs[i].added = true
			_ = f.SetCellStr(sheet, cellName(maxCol, 1), refs[i].col.Header)
			_ = f.SetCellStyle(sheet, cellName(maxCol, 1), cellName(maxCol, 1), w.st.header)
			_ = f.SetColWidth(sheet, colName(maxCol), colName(maxCol), max(refs[i].col.Width, 12))
			stats.NewColumns = append(stats.NewColumns, refs[i].col.Header)
		}
		byName[refs[i].col.Header] = &refs[i]
	}

	// Key columns: use the ones that already existed in the sheet, so a
	// workbook without, say, a Zone column still matches on Project + Name.
	var keyRefs []*colRef
	for _, k := range t.Key {
		if r := byName[k]; r != nil && !r.added {
			keyRefs = append(keyRefs, r)
		}
	}
	lastKey := byName[t.Key[len(t.Key)-1]]
	if len(keyRefs) == 0 || lastKey == nil || lastKey.added {
		w.res.Warnings = append(w.res.Warnings, fmt.Sprintf(
			"sheet %q: no %q column, so rows cannot be matched; sheet left unchanged",
			sheet, t.Key[len(t.Key)-1]))
		return nil
	}
	if len(keyRefs) < len(t.Key) {
		var names []string
		for _, k := range keyRefs {
			names = append(names, k.col.Header)
		}
		w.res.Warnings = append(w.res.Warnings, fmt.Sprintf(
			"sheet %q: matching rows on %s only", sheet, strings.Join(names, " + ")))
	}

	cell := func(r, col int) string {
		if r < len(rows) && col-1 < len(rows[r]) {
			return rows[r][col-1]
		}
		return ""
	}
	keyOfExisting := func(r int) (string, string) {
		vals := make([]string, len(keyRefs))
		for i, k := range keyRefs {
			vals[i] = cell(r, k.index)
		}
		return inventory.KeyOf(vals), strings.Join(nonEmpty(vals), " / ")
	}
	keyOfNew := func(row inventory.Row) (string, string) {
		vals := make([]string, len(keyRefs))
		for i, k := range keyRefs {
			vals[i] = inventory.Format(row[k.col.Header])
		}
		return inventory.KeyOf(vals), strings.Join(nonEmpty(vals), " / ")
	}

	existing := map[string][]int{} // key -> sheet row indexes (0-based in rows)
	for r := 1; r < len(rows); r++ {
		k, display := keyOfExisting(r)
		if display == "" {
			continue // blank or hand-added row without a key
		}
		existing[k] = append(existing[k], r)
	}

	var statusRef *colRef
	if w.opt.OnDelete == OnDeleteMark {
		statusRef = w.ensureStatusColumn(sheet, byHeader, &maxCol, &stats)
	}

	matched := map[int]bool{}
	freshKeys := map[string]bool{}
	nextRow := len(rows) + 1
	for _, row := range t.Rows {
		k, display := keyOfNew(row)
		freshKeys[k] = true
		var r = -1
		for _, cand := range existing[k] {
			if !matched[cand] {
				r = cand
				break
			}
		}
		if r < 0 { // new resource
			for _, ref := range refs {
				if v, ok := row[ref.col.Header]; ok && v != nil {
					if err := w.setValue(sheet, ref.index, nextRow, v, ref.col.Kind); err != nil {
						return err
					}
				}
			}
			w.res.Changes = append(w.res.Changes, Change{Sheet: sheet, Action: "Added", Key: display})
			stats.Added++
			nextRow++
			continue
		}

		matched[r] = true
		changed := false
		for _, ref := range refs {
			v, ok := row[ref.col.Header]
			if !ok || v == nil {
				continue // unknown this run: keep what is there
			}
			if ref.col.InsertOnly {
				continue // e.g. First Seen: only written when a row is added
			}
			old := cell(r, ref.index)
			if inventory.SameValue(old, v) {
				continue
			}
			if err := w.setValue(sheet, ref.index, r+1, v, ref.col.Kind); err != nil {
				return err
			}
			changed = true
			if ref.col.Track && !ref.added && !(old == "" && inventory.Format(v) == "") {
				w.res.Changes = append(w.res.Changes, Change{
					Sheet: sheet, Action: "Changed", Key: display,
					Field: ref.col.Header, Old: old, New: inventory.Format(v),
				})
			}
		}
		if statusRef != nil && strings.HasPrefix(cell(r, statusRef.index), "Deleted") {
			_ = f.SetCellStr(sheet, cellName(statusRef.index, r+1), "")
			changed = true
			w.res.Changes = append(w.res.Changes, Change{Sheet: sheet, Action: "Restored", Key: display})
		}
		if changed {
			stats.Updated++
		}
	}

	// Rows whose resource is gone.
	var gone []int
	for k, rs := range existing {
		for _, r := range rs {
			if matched[r] {
				continue
			}
			if freshKeys[k] {
				// A second row for a resource that exists: a duplicate in the
				// sheet. Keep it and point it out rather than "deleting" it.
				_, display := keyOfExisting(r)
				w.res.Warnings = append(w.res.Warnings, fmt.Sprintf(
					"sheet %q row %d: duplicate row for %s, left unchanged", sheet, r+1, display))
				stats.Duplicates++
				continue
			}
			vals := map[string]string{}
			for _, ref := range refs {
				if !ref.added {
					vals[ref.col.Header] = cell(r, ref.index)
				}
			}
			if t.CanDelete != nil && t.CanDelete(vals) {
				gone = append(gone, r)
			} else {
				stats.Stale++
			}
		}
	}
	sort.Ints(gone)

	if len(gone) > 0 {
		today := w.opt.Now.Format("2006-01-02")
		switch w.opt.OnDelete {
		case OnDeleteMove:
			if err := w.moveToDeleted(sheet, t, rows, gone, maxCol, today); err != nil {
				return err
			}
			for i := len(gone) - 1; i >= 0; i-- {
				if err := f.RemoveRow(sheet, gone[i]+1); err != nil {
					return err
				}
			}
		case OnDeleteMark:
			for _, r := range gone {
				if !strings.HasPrefix(cell(r, statusRef.index), "Deleted") {
					_ = f.SetCellStr(sheet, cellName(statusRef.index, r+1), "Deleted "+today)
				}
			}
		}
		for _, r := range gone {
			_, display := keyOfExisting(r)
			if statusRef != nil && strings.HasPrefix(cell(r, statusRef.index), "Deleted") {
				continue // already reported in an earlier run
			}
			w.res.Changes = append(w.res.Changes, Change{Sheet: sheet, Action: "Deleted", Key: display})
			stats.Deleted++
		}
	}

	stats.Rows = len(t.Rows)
	w.res.Sheets = append(w.res.Sheets, stats)
	return nil
}

func (w *writer) ensureStatusColumn(sheet string, byHeader map[string]int, maxCol *int, stats *SheetStats) *colRef {
	c := inventory.Column{Header: statusHeader, Width: 18}
	if i, ok := byHeader[inventory.NormalizeHeader(statusHeader)]; ok {
		return &colRef{col: c, index: i}
	}
	*maxCol++
	_ = w.f.SetCellStr(sheet, cellName(*maxCol, 1), statusHeader)
	_ = w.f.SetCellStyle(sheet, cellName(*maxCol, 1), cellName(*maxCol, 1), w.st.header)
	_ = w.f.SetColWidth(sheet, colName(*maxCol), colName(*maxCol), 18)
	stats.NewColumns = append(stats.NewColumns, statusHeader)
	return &colRef{col: c, index: *maxCol, added: true}
}

// moveToDeleted copies rows (0-based indexes into rows) to "Deleted <sheet>",
// keeping cell types and styles, and adds a "Deleted On" date.
func (w *writer) moveToDeleted(sheet string, t *inventory.Table, rows [][]string, gone []int, maxCol int, today string) error {
	f := w.f
	header := make([]string, maxCol)
	for i := 1; i <= maxCol; i++ {
		header[i-1], _ = f.GetCellValue(sheet, cellName(i, 1))
	}

	targetName := truncateSheetName("Deleted " + sheet)
	var aliases []string
	for _, a := range t.SheetAliases {
		aliases = append(aliases, "Deleted "+a)
	}
	target := w.findSheet(targetName, aliases...)

	// targetCol[i] is the column in the target sheet for source column i+1.
	targetCol := make([]int, maxCol)
	var dateCol, nextRow int

	if target == "" {
		target = targetName
		if _, err := f.NewSheet(target); err != nil {
			return err
		}
		for i, h := range header {
			targetCol[i] = i + 1
			if h != "" {
				_ = f.SetCellStr(target, cellName(i+1, 1), h)
			}
			if wd, err := f.GetColWidth(sheet, colName(i+1)); err == nil {
				_ = f.SetColWidth(target, colName(i+1), colName(i+1), wd)
			}
		}
		dateCol = maxCol + 1
		_ = f.SetCellStr(target, cellName(dateCol, 1), deletedOn)
		_ = f.SetCellStyle(target, "A1", cellName(dateCol, 1), w.st.deletedHeader)
		_ = f.SetColWidth(target, colName(dateCol), colName(dateCol), 12)
		_ = f.SetPanes(target, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})
		nextRow = 2
	} else {
		trows, err := f.GetRows(target, excelize.Options{RawCellValue: true})
		if err != nil {
			return err
		}
		var theader []string
		if len(trows) > 0 {
			theader = trows[0]
		}
		tmax := 0
		for _, r := range trows {
			tmax = max(tmax, len(r))
		}
		tBy := map[string]int{}
		for i, h := range theader {
			if n := inventory.NormalizeHeader(h); n != "" {
				if _, dup := tBy[n]; !dup {
					tBy[n] = i + 1
				}
			}
		}
		addCol := func(h string) int {
			tmax++
			_ = f.SetCellStr(target, cellName(tmax, 1), h)
			_ = f.SetCellStyle(target, cellName(tmax, 1), cellName(tmax, 1), w.st.deletedHeader)
			tBy[inventory.NormalizeHeader(h)] = tmax
			return tmax
		}
		for i, h := range header {
			n := inventory.NormalizeHeader(h)
			switch {
			case n != "":
				if c, ok := tBy[n]; ok {
					targetCol[i] = c
				} else {
					targetCol[i] = addCol(h)
				}
			case i < len(theader) && strings.TrimSpace(theader[i]) == "" || i >= len(theader):
				targetCol[i] = i + 1 // headerless data column: same position
			}
		}
		if c, ok := tBy[inventory.NormalizeHeader(deletedOn)]; ok {
			dateCol = c
		} else {
			dateCol = addCol(deletedOn)
		}
		nextRow = len(trows) + 1
	}

	for _, r := range gone {
		for i := 0; i < maxCol; i++ {
			if targetCol[i] == 0 {
				continue
			}
			src := cellName(i+1, r+1)
			dst := cellName(targetCol[i], nextRow)
			raw := ""
			if i < len(rows[r]) {
				raw = rows[r][i]
			}
			if raw == "" {
				continue
			}
			typ, _ := f.GetCellType(sheet, src)
			num, isNum := strconv.ParseFloat(raw, 64)
			if (typ == excelize.CellTypeUnset || typ == excelize.CellTypeNumber) && isNum == nil {
				_ = f.SetCellFloat(target, dst, num, -1, 64)
			} else if typ == excelize.CellTypeBool {
				_ = f.SetCellBool(target, dst, raw == "1" || strings.EqualFold(raw, "true"))
			} else {
				_ = f.SetCellStr(target, dst, raw)
			}
			if styleID, err := f.GetCellStyle(sheet, src); err == nil && styleID != 0 {
				_ = f.SetCellStyle(target, dst, dst, styleID)
			}
		}
		_ = f.SetCellStr(target, cellName(dateCol, nextRow), today)
		nextRow++
	}
	return nil
}

func truncateSheetName(s string) string {
	r := []rune(s)
	if len(r) > 31 {
		r = r[:31]
	}
	return string(r)
}

// summary rewrites the Summary sheet.
func (w *writer) summary(lines []inventory.SummaryLine) error {
	f := w.f
	name := w.findSheet(SummarySheet)
	if name == "" {
		name = SummarySheet
		if _, err := f.NewSheet(name); err != nil {
			return err
		}
	} else {
		rows, _ := f.GetRows(name)
		for i := len(rows); i >= 1; i-- {
			_ = f.RemoveRow(name, i)
		}
	}
	bold, _ := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	title, _ := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true, Size: 14, Color: "1F4E78"}})
	_ = f.SetCellStr(name, "A1", "Google Cloud Inventory")
	_ = f.SetCellStyle(name, "A1", "A1", title)
	quiet, _ := f.NewStyle(&excelize.Style{Font: &excelize.Font{Size: 10, Color: "7F7F7F"}})
	_ = f.SetCellStr(name, "A2", "Made with the Sidetable CLI. See it live, with history and savings, at https://sidetable.io")
	_ = f.SetCellStyle(name, "A2", "A2", quiet)
	_ = f.SetColWidth(name, "A", "A", 34)
	_ = f.SetColWidth(name, "B", "B", 60)
	for i, l := range lines {
		row := i + 3
		if l.Label != "" {
			_ = f.SetCellStr(name, cellName(1, row), l.Label)
			_ = f.SetCellStyle(name, cellName(1, row), cellName(1, row), bold)
		}
		switch v := l.Value.(type) {
		case nil:
		case int:
			_ = f.SetCellInt(name, cellName(2, row), int64(v))
		case int64:
			_ = f.SetCellInt(name, cellName(2, row), v)
		case float64:
			_ = f.SetCellFloat(name, cellName(2, row), v, -1, 64)
		default:
			_ = f.SetCellStr(name, cellName(2, row), inventory.Format(v))
		}
	}
	return nil
}

// log appends this run's changes to the Sync Log sheet.
func (w *writer) log() error {
	f := w.f
	name := w.findSheet(LogSheet)
	headers := []string{"Time", "Sheet", "Action", "Resource", "Field", "Old Value", "New Value"}
	next := 2
	if name == "" {
		name = LogSheet
		if _, err := f.NewSheet(name); err != nil {
			return err
		}
		for i, h := range headers {
			_ = f.SetCellStr(name, cellName(i+1, 1), h)
		}
		_ = f.SetCellStyle(name, "A1", cellName(len(headers), 1), w.st.header)
		for i, wd := range []float64{17, 14, 10, 44, 16, 22, 22} {
			_ = f.SetColWidth(name, colName(i+1), colName(i+1), wd)
		}
		_ = f.SetPanes(name, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})
	} else {
		rows, err := f.GetRows(name)
		if err != nil {
			return err
		}
		next = len(rows) + 1
	}

	ts := w.opt.Now.Format("2006-01-02 15:04")
	var parts []string
	for _, s := range w.res.Sheets {
		if s.Created {
			parts = append(parts, fmt.Sprintf("%s: created with %d rows", s.Sheet, s.Rows))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %d added, %d updated, %d deleted", s.Sheet, s.Added, s.Updated, s.Deleted))
	}
	write := func(vals ...string) {
		for i, v := range vals {
			if v != "" {
				_ = f.SetCellStr(name, cellName(i+1, next), v)
			}
		}
		next++
	}
	write(ts, "", "Run", strings.Join(parts, "; "))
	for _, c := range w.res.Changes {
		write(ts, c.Sheet, c.Action, c.Key, c.Field, c.Old, c.New)
	}
	return nil
}
