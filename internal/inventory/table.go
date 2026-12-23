// Package inventory defines the tables sidetable writes, independent of the
// output format.
package inventory

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Kind is a column's value type.
type Kind int

// Column kinds.
const (
	Text Kind = iota
	Number
	Integer
)

// LabelPrefix starts the header of every label column, e.g. "label:env".
const LabelPrefix = "label:"

// Column describes one column sidetable manages.
type Column struct {
	Header  string
	Aliases []string // other header spellings accepted when updating a workbook
	Kind    Kind
	// Track logs changes to this column in the Sync Log.
	Track bool
	// InsertOnly columns are written when a row is first added, never updated.
	InsertOnly bool
	Width      float64
}

// Row holds one record, keyed by column header.
type Row map[string]any

// Table is one sheet of inventory.
type Table struct {
	Sheet        string
	SheetAliases []string
	// Key lists the headers that identify a row across runs.
	Key     []string
	Columns []Column
	// UserColumns are empty columns added to new sheets for people to fill in.
	UserColumns []string
	Rows        []Row
	// CanDelete reports whether an existing row that is missing from Rows has
	// really been deleted (its project was fully scanned). It receives the
	// row's existing values keyed by column header.
	CanDelete func(existing map[string]string) bool
}

// AddLabelColumns appends one tracked column per label key found in rows,
// sorted by key.
func (t *Table) AddLabelColumns() {
	keys := map[string]bool{}
	for _, r := range t.Rows {
		for h := range r {
			if strings.HasPrefix(h, LabelPrefix) {
				keys[h] = true
			}
		}
	}
	var sorted []string
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		t.Columns = append(t.Columns, Column{Header: k, Track: true, Width: 14})
	}
}

// Column returns the column with the given header.
func (t *Table) Column(header string) (Column, bool) {
	for _, c := range t.Columns {
		if c.Header == header {
			return c, true
		}
	}
	return Column{}, false
}

// KeyOf builds the identity of a row from its key column values.
func KeyOf(values []string) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = strings.ToLower(strings.TrimSpace(v))
	}
	return strings.Join(parts, "\x1f")
}

// RowKey returns the key of a collected row.
func (t *Table) RowKey(r Row) string {
	vals := make([]string, len(t.Key))
	for i, k := range t.Key {
		vals[i] = Format(r[k])
	}
	return KeyOf(vals)
}

// NormalizeHeader makes headers comparable: lower case, without spaces,
// punctuation or line breaks, so "PROJECT_ID", "Project ID" and "project-id"
// match. The "label:" prefix is kept.
func NormalizeHeader(h string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == ':' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Format renders a value as text, the way it is compared and written to CSV.
func Format(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(Round(x), 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		if x {
			return "Yes"
		}
		return "No"
	default:
		return fmt.Sprint(x)
	}
}

// Round keeps two decimals.
func Round(f float64) float64 {
	return math.Round(f*100) / 100
}

// SameValue compares an existing cell's text with a new value, treating
// numbers that round to the same value as equal.
func SameValue(old string, v any) bool {
	n := Format(v)
	o := strings.TrimSpace(old)
	if o == n {
		return true
	}
	of, err1 := strconv.ParseFloat(o, 64)
	nf, err2 := strconv.ParseFloat(n, 64)
	if err1 == nil && err2 == nil {
		return Round(of) == Round(nf)
	}
	return false
}

// SummaryLine is one label/value row of the Summary sheet.
type SummaryLine struct {
	Label string
	Value any
}
