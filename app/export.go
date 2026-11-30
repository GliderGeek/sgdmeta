// Writing an export view to an Excel file.
package main

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/xuri/excelize/v2"
)

const (
	excelMaxRows = 1_048_576
	sheetName    = "Export"
)

const defaultOutName = "sgdmeta-export"

// outBase turns user input into a plain file name without extension.
func outBase(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	if strings.HasSuffix(strings.ToLower(name), ".xlsx") {
		name = name[:len(name)-len(".xlsx")]
	}
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = defaultOutName
	}
	return name
}

// writeExport writes all rows of v to path. It writes to a temporary file
// next to it first, so a failed export never leaves half a file behind.
// progress is called now and then with the number of rows written.
func writeExport(db *sql.DB, v View, path string, total int64, progress func(int64)) error {
	if total+1 > excelMaxRows {
		return fmt.Errorf("deze export heeft %d rijen; Excel kan er maximaal %d aan. "+
			"Maak de selectie kleiner", total, excelMaxRows-1)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sgdmeta-export-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpName) // no-op after a successful rename

	if err := writeXLSX(db, v, tmpName, progress); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, 0o644) // CreateTemp makes it private
	if err := os.Rename(tmpName, path); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("kan %s niet overschrijven; is het bestand nog open in Excel?", filepath.Base(path))
		}
		return err
	}
	return nil
}

func reportEvery(progress func(int64)) func() {
	var n int64
	return func() {
		n++
		if progress != nil && n%5000 == 0 {
			progress(n)
		}
	}
}

func writeXLSX(db *sql.DB, v View, path string, progress func(int64)) error {
	f := excelize.NewFile()
	defer f.Close()
	if err := f.SetSheetName("Sheet1", sheetName); err != nil {
		return err
	}
	cols := v.columns()
	var err error
	if v.perDossier() {
		err = writeLinked(f, db, v, cols, progress)
	} else {
		err = writeStreamed(f, db, v, cols, progress)
	}
	if err != nil {
		return err
	}
	// Not SaveAs: that picks the format from the extension, and the
	// temporary file has none.
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := f.WriteTo(out); err != nil {
		return err
	}
	return out.Close()
}

func headerRow(f *excelize.File, cols []column) ([]any, error) {
	bold, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	if err != nil {
		return nil, err
	}
	header := make([]any, len(cols))
	for i, c := range cols {
		header[i] = excelize.Cell{StyleID: bold, Value: c.Label}
	}
	return header, nil
}

var freezeHeader = &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"}

// writeStreamed writes row by row, for any number of rows (a row per
// document can be hundreds of thousands). The stream writer cannot make
// hyperlinks, so links stay plain text here.
func writeStreamed(f *excelize.File, db *sql.DB, v View, cols []column, progress func(int64)) error {
	sw, err := f.NewStreamWriter(sheetName)
	if err != nil {
		return err
	}
	for i, c := range cols {
		if err := sw.SetColWidth(i+1, i+1, c.width); err != nil {
			return err
		}
	}
	if err := sw.SetPanes(freezeHeader); err != nil {
		return err
	}
	header, err := headerRow(f, cols)
	if err != nil {
		return err
	}
	if err := sw.SetRow("A1", header); err != nil {
		return err
	}
	row := 1
	tick := reportEvery(progress)
	cells := make([]any, len(cols))
	err = v.eachRow(db, 0, func(rec []string) error {
		row++
		for i, s := range rec {
			cells[i] = s
		}
		cell, _ := excelize.CoordinatesToCellName(1, row)
		tick()
		return sw.SetRow(cell, cells)
	})
	if err != nil {
		return err
	}
	return sw.Flush()
}

// excelMaxLinks is how many hyperlinks Excel accepts on one worksheet.
const excelMaxLinks = 65_530

// writeLinked writes through the regular API, which can make hyperlinks.
// Used for a row per dossier: at most some tens of thousands of rows.
func writeLinked(f *excelize.File, db *sql.DB, v View, cols []column, progress func(int64)) error {
	for i, c := range cols {
		name, _ := excelize.ColumnNumberToName(i + 1)
		if err := f.SetColWidth(sheetName, name, name, c.width); err != nil {
			return err
		}
	}
	if err := f.SetPanes(sheetName, freezeHeader); err != nil {
		return err
	}
	header, err := headerRow(f, cols)
	if err != nil {
		return err
	}
	if err := f.SetSheetRow(sheetName, "A1", &header); err != nil {
		return err
	}
	linkStyle, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Color: "0563C1", Underline: "single"}})
	if err != nil {
		return err
	}

	row, links := 1, 0
	tick := reportEvery(progress)
	err = v.eachRow(db, 0, func(rec []string) error {
		row++
		vals := make([]any, len(rec))
		for i, s := range rec {
			vals[i] = s
		}
		cell, _ := excelize.CoordinatesToCellName(1, row)
		if err := f.SetSheetRow(sheetName, cell, &vals); err != nil {
			return err
		}
		for i, c := range cols {
			if !c.Link || rec[i] == "" || links >= excelMaxLinks {
				continue
			}
			cell, _ := excelize.CoordinatesToCellName(i+1, row)
			if err := f.SetCellHyperLink(sheetName, cell, rec[i], "External"); err != nil {
				return err
			}
			if err := f.SetCellStyle(sheetName, cell, cell, linkStyle); err != nil {
				return err
			}
			links++
		}
		tick()
		return nil
	})
	return err
}
