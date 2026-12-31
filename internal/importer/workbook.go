package importer

import (
	"fmt"
	"io"

	"github.com/xuri/excelize/v2"
)

// Sheet is one tab of a workbook: its name and its cell text, row by row,
// in the order the tabs appear.
type Sheet struct {
	Name string
	Rows [][]string
}

// ReadWorkbook reads every tab of an .xlsx file (as downloaded from Google
// Sheets via File → Download → Microsoft Excel).
func ReadWorkbook(r io.Reader) ([]Sheet, error) {
	f, err := excelize.OpenReader(r)
	if err != nil {
		return nil, fmt.Errorf("open xlsx: %w", err)
	}
	defer f.Close()
	var out []Sheet
	for _, name := range f.GetSheetList() {
		rows, err := f.GetRows(name)
		if err != nil {
			return nil, fmt.Errorf("sheet %q: %w", name, err)
		}
		out = append(out, Sheet{Name: name, Rows: rows})
	}
	return out, nil
}
