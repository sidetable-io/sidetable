package sheet

import (
	"encoding/csv"
	"os"
	"path/filepath"
	"strings"

	"github.com/sidetable-io/sidetable/internal/inventory"
)

// WriteCSV writes one CSV file per table into dir and returns the paths.
// Files start with a UTF-8 byte order mark so Excel shows non-Latin text
// (Hebrew, for example) correctly.
func WriteCSV(dir string, tables []*inventory.Table) ([]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	var paths []string
	for _, t := range tables {
		path := filepath.Join(dir, strings.ToLower(strings.ReplaceAll(t.Sheet, " ", "_"))+".csv")
		if err := writeOneCSV(path, t); err != nil {
			return paths, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}

func writeOneCSV(path string, t *inventory.Table) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString("\xEF\xBB\xBF"); err != nil {
		return err
	}
	w := csv.NewWriter(f)
	header := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		header[i] = c.Header
	}
	if err := w.Write(header); err != nil {
		return err
	}
	for _, r := range t.Rows {
		rec := make([]string, len(t.Columns))
		for i, c := range t.Columns {
			rec[i] = inventory.Format(r[c.Header])
		}
		if err := w.Write(rec); err != nil {
			return err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	return f.Close()
}
