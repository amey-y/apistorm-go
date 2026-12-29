package sheet

import (
	"bytes"
	"encoding/csv"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestCSVRoundTrip(t *testing.T) {
	rows := [][]string{{"911", `say "hi", ok`}, {"912", "two\nlines"}, {"913", " padded "}, {"914", "नमस्ते 😀"}, {"915", ""}}
	var b bytes.Buffer
	w, _ := New("csv", &b, Options{Headers: []string{"phone", "message"}, Columns: 2})
	for _, r := range rows {
		w.Write(toBytes(r))
	}
	w.Close()
	got, err := csv.NewReader(&b).ReadAll()
	if err != nil || len(got) != 6 {
		t.Fatal(err, len(got))
	}
	for i, r := range rows {
		if strings.Join(got[i+1], "|") != strings.Join(r, "|") {
			t.Errorf("row %d: %q", i, got[i+1])
		}
	}
}

func TestRowsPerFile(t *testing.T) {
	for _, c := range []struct {
		f      string
		h      bool
		custom int64
		want   int64
	}{{"csv", true, 0, 0}, {"csv", true, 10, 10}, {"xlsx", true, 0, 1048575}, {"xlsx", false, 0, 1048576}, {"xls", true, 0, 65535}, {"xls", false, 70000, 65536}, {"xls", true, 100, 100}} {
		if got := RowsPerFile(c.f, c.h, c.custom); got != c.want {
			t.Errorf("%+v: got %d", c, got)
		}
	}
}

// Writes sample files for verify/check_files.py, which reads them with independent libraries.
func TestSamples(t *testing.T) {
	dir := os.Getenv("SAMPLE_DIR")
	if dir == "" {
		t.Skip("SAMPLE_DIR is not set")
	}
	write := func(name, format string, o Options, n int, row func(int) []string) {
		f, err := os.Create(dir + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		o.TempDir = dir
		w, err := New(format, f, o)
		if err != nil {
			t.Fatal(err)
		}
		for i := range n {
			if err := w.Write(toBytes(row(i))); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	phone := func(i int) string { return strconv.Itoa(919800000000 + i) }
	mixed := func(i int) []string {
		s := []string{"plain " + phone(i), `<b> & "q", 'x'` + "\nline 2", "नमस्ते 😀 " + phone(i), "", strings.Repeat("long-", i%4000), strings.Repeat("é😀", i%3000)}[i%6]
		return []string{phone(i), s, "T" + strconv.Itoa(i%7)}
	}
	for _, f := range []string{"xls", "xlsx"} {
		write("tiny."+f, f, Options{Columns: 1}, 1, func(i int) []string { return []string{phone(i)} })
		write("empty."+f, f, Options{Columns: 1}, 0, nil)
		write("numeric."+f, f, Options{Columns: 1, Numeric: true, Headers: []string{"phone_number"}}, 100, func(i int) []string { return []string{phone(i)} })
		write("mixed."+f, f, Options{Columns: 3, Headers: []string{"phone_number", "message", "template_id"}}, 12000, mixed)
	}
	write("full.xls", "xls", Options{Columns: 1, Headers: []string{"phone_number"}}, 65535, func(i int) []string { return []string{phone(i)} })
}
