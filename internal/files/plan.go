package files

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"apistorm/internal/gen"
	"apistorm/internal/sheet"
)

// FormatPlan is one output in one format: the campaign itself, or an opt-out or blacklist file.
type FormatPlan struct {
	Kind        string `json:"kind,omitempty"` // empty for the campaign
	Format      string `json:"format"`
	Rows        int64  `json:"rows"`
	Files       int64  `json:"files"`
	RowsPerFile int64  `json:"rows_per_file"` // data rows; 0 means everything in one file
	Bytes       int64  `json:"bytes"`         // estimate

	list int // index of the list, or campaign
}

const campaign = -1

const maxFiles = 10_000 // per format

type counter int64

func (c *counter) Write(p []byte) (int, error) { *c += counter(len(p)); return len(p), nil }

func sheetOptions(g *gen.Generator, list int, tmp string) sheet.Options {
	s, headers := g.Spec, g.Headers()
	if list != campaign {
		headers = headers[:1]
	}
	o := sheet.Options{Columns: len(headers), Delimiter: s.Delimiter[0], BOM: s.BOM, Numeric: s.ExcelNumeric, TempDir: tmp}
	if s.HasHeader() {
		o.Headers = headers
	}
	return o
}

// source returns the function that fills one row of the campaign or of a list.
func source(g *gen.Generator, list int) func(int64, *gen.Row) {
	if list == campaign {
		return g.Row
	}
	return func(i int64, r *gen.Row) { g.ListRow(list, i, r) }
}

// smsParts estimates the parts of all messages from a sample.
func smsParts(g *gen.Generator) int64 {
	n := min(g.Rows(), 3000)
	at := g.Sample(n)
	var r gen.Row
	var parts int
	for i := range n {
		g.Row(at(i), &r)
		parts += gen.SMS(r.Cells[1]).Parts
	}
	return int64(float64(parts) / float64(n) * float64(g.Rows()))
}

// plan works out the files and estimates their size by writing a sample of real rows.
// tmp is a folder on disk for large samples; the Docker image has no /tmp.
func plan(g *gen.Generator, tmp string) ([]FormatPlan, error) {
	s := g.Spec
	var out []FormatPlan
	for i := range len(s.Formats) * (1 + len(g.Lists())) {
		f, list := s.Formats[i%len(s.Formats)], i/len(s.Formats)-1
		p := FormatPlan{Format: f, Rows: s.Count, list: list, Files: 1, RowsPerFile: sheet.RowsPerFile(f, s.HasHeader(), s.RowsPerFile)}
		spread := g.Sample
		if list != campaign {
			p.Kind, p.Rows = g.Lists()[list].Kind, g.Lists()[list].Rows()
			spread = func(int64) func(int64) int64 { return func(i int64) int64 { return i } }
		}
		if p.RowsPerFile > 0 {
			p.Files = max(1, (p.Rows+p.RowsPerFile-1)/p.RowsPerFile)
		}
		sample := min(p.Rows, 3000)
		if p.Files > maxFiles {
			return nil, fmt.Errorf("this would create %d %s files; the limit is %d, so raise the rows per file", p.Files, f, maxFiles)
		}
		measure := func(rows int64) (int64, error) {
			var c counter
			w, err := sheet.New(f, &c, sheetOptions(g, list, tmp))
			if err != nil {
				return 0, err
			}
			var r gen.Row
			row, at := source(g, list), spread(max(1, rows))
			for i := range rows {
				row(at(i), &r)
				if err := w.Write(r.Cells); err != nil {
					return 0, err
				}
			}
			err = w.Close()
			return int64(c), err
		}
		empty, err := measure(0)
		if err != nil {
			return nil, err
		}
		full, err := measure(sample)
		if err != nil {
			return nil, err
		}
		p.Bytes = p.Files*empty + int64(float64(max(0, full-empty))/float64(max(1, sample))*float64(p.Rows))
		out = append(out, p)
	}
	return out, nil
}

// cleanName checks a file name typed by the user and drops an extension the app adds itself.
func cleanName(name string, now time.Time) (string, error) {
	name = strings.TrimSpace(name)
	for _, e := range []string{".csv", ".xlsx", ".xls"} {
		if len(name) > len(e) && strings.EqualFold(name[len(name)-len(e):], e) {
			name = name[:len(name)-len(e)]
			break
		}
	}
	if name == "" {
		return now.Format("numbers_20060102_150405"), nil
	}
	if utf8.RuneCountInString(name) > 100 {
		return "", fmt.Errorf("the file name is longer than 100 characters")
	}
	if strings.HasPrefix(name, ".") || strings.ContainsAny(name, `/\:*?"<>|`) || strings.ContainsFunc(name, unicode.IsControl) {
		return "", fmt.Errorf(`the file name cannot start with a dot or contain / \ : * ? " < > |`)
	}
	return name, nil
}

// cleanDir turns the save directory into a path relative to the output root.
func cleanDir(dir, root string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", nil
	}
	if filepath.IsAbs(dir) {
		rel, err := filepath.Rel(root, filepath.Clean(dir))
		if err != nil || !filepath.IsLocal(rel) {
			return "", fmt.Errorf("the save directory must be inside %s on the server", root)
		}
		dir = rel
	}
	dir = filepath.Clean(dir)
	if !filepath.IsLocal(dir) || strings.ContainsFunc(dir, unicode.IsControl) || strings.Contains(dir, `\`) {
		return "", fmt.Errorf("the save directory must be a folder inside %s on the server", root)
	}
	if len(dir) > 200 {
		return "", fmt.Errorf("the save directory is longer than 200 characters")
	}
	if dir != "." {
		for part := range strings.SplitSeq(dir, string(filepath.Separator)) {
			if strings.HasPrefix(part, ".") {
				return "", fmt.Errorf("folders in the save directory cannot start with a dot")
			}
		}
	}
	return dir, nil
}

type Preview struct {
	Headers   []string         `json:"headers"`
	Rows      [][]string       `json:"rows"`
	Problems  map[string]int64 `json:"problems"`
	Issues    []gen.Issue      `json:"issues"` // the first few
	Warnings  []string         `json:"warnings"`
	Capacity  int64            `json:"capacity"`
	Seed      int64            `json:"seed"`
	Files     []FormatPlan     `json:"files"`
	SMS       []gen.SMSInfo    `json:"sms,omitempty"`       // for each row in Rows, message layout only
	SMSParts  int64            `json:"sms_parts,omitempty"` // estimate for all rows
	Lists     []gen.ListInfo   `json:"lists,omitempty"`
	Bytes     int64            `json:"bytes"`
	FreeBytes int64            `json:"free_bytes"`
	Fits      bool             `json:"fits"`
}
