// Package sheet writes CSV, XLSX and XLS files as streams, one row at a time.
package sheet

import (
	"bufio"
	"fmt"
	"io"
)

// Row limits per sheet, header included.
const (
	MaxXLSX = 1_048_576
	MaxXLS  = 65_536
)

type Writer interface {
	Write(cells [][]byte) error
	Close() error // finishes the file; the underlying writer stays open
}

type Options struct {
	Headers   []string // nil for none
	Columns   int
	Delimiter byte
	BOM       bool
	Numeric   bool   // store the first column as numbers in Excel files
	TempDir   string // where the XLS writer may spill
}

func New(format string, w io.Writer, o Options) (Writer, error) {
	switch format {
	case "csv":
		return newCSV(w, o)
	case "xlsx":
		return newXLSX(w, o)
	case "xls":
		return newXLS(w, o)
	}
	return nil, fmt.Errorf("unknown format %q", format)
}

// RowsPerFile is how many data rows fit in one file, or 0 for no limit.
func RowsPerFile(format string, header bool, custom int64) int64 {
	limit := int64(0)
	switch format {
	case "xlsx":
		limit = MaxXLSX
	case "xls":
		limit = MaxXLS
	}
	if limit > 0 && header {
		limit--
	}
	if custom > 0 && (limit == 0 || custom < limit) {
		return custom
	}
	return limit
}

// isNumeric reports whether b can be stored as an Excel number without losing digits.
func isNumeric(b []byte) bool {
	if len(b) == 0 || len(b) > 15 || (b[0] == '0' && len(b) > 1) {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

type csvWriter struct {
	w     *bufio.Writer
	delim byte
}

func newCSV(w io.Writer, o Options) (Writer, error) {
	c := &csvWriter{bufio.NewWriterSize(w, 256<<10), o.Delimiter}
	if c.delim == 0 {
		c.delim = ','
	}
	if o.BOM {
		c.w.WriteString("\ufeff")
	}
	if o.Headers != nil {
		return c, c.Write(toBytes(o.Headers))
	}
	return c, nil
}

func toBytes(s []string) [][]byte {
	out := make([][]byte, len(s))
	for i := range s {
		out[i] = []byte(s[i])
	}
	return out
}

func (c *csvWriter) Write(cells [][]byte) error {
	for i, b := range cells {
		if i > 0 {
			c.w.WriteByte(c.delim)
		}
		if !c.needsQuotes(b) {
			c.w.Write(b)
			continue
		}
		c.w.WriteByte('"')
		for _, ch := range b {
			if ch == '"' {
				c.w.WriteByte('"')
			}
			c.w.WriteByte(ch)
		}
		c.w.WriteByte('"')
	}
	return c.w.WriteByte('\n') // bufio keeps the first error and returns it here
}

func (c *csvWriter) needsQuotes(b []byte) bool {
	for _, ch := range b {
		if ch == c.delim || ch == '"' || ch == '\n' || ch == '\r' {
			return true
		}
	}
	return len(b) > 0 && (b[0] == ' ' || b[len(b)-1] == ' ')
}

func (c *csvWriter) Close() error { return c.w.Flush() }
