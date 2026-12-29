package server

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"apistorm/internal/files"
	"apistorm/internal/gen"
	"apistorm/internal/load"
	"apistorm/internal/model"
	"apistorm/internal/store"
)

const maxNumbers = 100_000_000

func (s *Server) startFiles() error {
	set, err := s.settings()
	if err != nil {
		return err
	}
	s.files, err = files.NewManager(files.Config{DataDir: filepath.Join(s.cfg.DataDir, "generator"), OutputDir: filepath.Join(s.cfg.DataDir, "files"), MaxCount: maxNumbers,
		Retention: days(set.FileDays), MinFree: 512 << 20, Parallel: 2, Log: s.cfg.Log, Changed: func() { s.hub.emit("", "files-changed", ok{}) }})
	return err
}

func days(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }

func fileErr(err error) error {
	var p files.Problem
	switch {
	case errors.Is(err, files.ErrNotFound):
		return store.ErrNotFound
	case errors.As(err, &p):
		return model.Errf(400, "%s", upper(p.Error()))
	}
	return err
}

func upper(s string) string {
	if s != "" && s[0] >= 'a' && s[0] <= 'z' {
		return strings.ToUpper(s[:1]) + s[1:]
	}
	return s
}

// GenPreset is a saved definition of the number generator.
type GenPreset struct {
	ID   string   `json:"id"`
	Rev  int64    `json:"rev,omitempty"`
	Name string   `json:"name"`
	Spec gen.Spec `json:"spec"`
}

func (p *GenPreset) check() error {
	if p.Name = strings.TrimSpace(p.Name); p.Name == "" {
		return model.Errf(400, "The preset needs a name")
	}
	x := p.Spec // the original keeps "a random seed" and "today"
	if err := x.Normalize(maxNumbers); err != nil {
		return model.Errf(400, "%s", upper(err.Error()))
	}
	return nil
}

func (s *Server) fileRoutes() {
	crud(s, "/api/generator/presets", "genpreset", func(p *GenPreset) (*string, *int64) { return &p.ID, &p.Rev }, func(p *GenPreset) string { return p.Name }, (*GenPreset).check)
	s.route("GET /api/generator", store.Viewer, func(*call) (any, error) {
		set, err := s.settings()
		return ok{"languages": gen.Languages, "maxCount": maxNumbers, "retentionDays": set.FileDays, "folder": s.files.Config().OutputDir}, err
	})
	spec := func(c *call) (*gen.Spec, error) {
		var b json.RawMessage
		if err := c.read(&b); err != nil {
			return nil, err
		}
		return readSpec(b)
	}
	s.route("POST /api/generator/preview", store.Editor, func(c *call) (any, error) {
		v, err := spec(c)
		if err != nil {
			return nil, err
		}
		p, err := s.files.Preview(v)
		return p, fileErr(err)
	})
	s.route("POST /api/generator/generate", store.Editor, func(c *call) (any, error) {
		v, err := spec(c)
		if err != nil {
			return nil, err
		}
		j, err := s.files.Submit(v)
		return j, fileErr(err)
	})
	// a few rows as test data, together with what the application should make of them
	s.route("POST /api/generator/rows", store.Editor, func(c *call) (any, error) {
		v, err := spec(c)
		if err != nil {
			return nil, err
		}
		if v.Count > 10_000 {
			return nil, model.Errf(400, "At most 10000 rows can be taken over. Create a file for more.")
		}
		g, err := newRows(v)
		if err != nil {
			return nil, err
		}
		st := g.g.NewStats()
		r := gen.Row{Stats: st}
		rows := make([][]string, v.Count)
		for i := range v.Count {
			g.g.Row(i, &r)
			for _, x := range r.Cells {
				rows[i] = append(rows[i], string(x))
			}
		}
		return ok{"headers": g.heads, "rows": rows, "expected": st.Groups(), "seed": v.Seed}, nil
	})

	s.route("GET /api/files", store.Viewer, func(*call) (any, error) { return s.files.List(), nil })
	s.route("DELETE /api/files/{id}", store.Editor, func(c *call) (any, error) { return nil, fileErr(s.files.Delete(c.id())) })
	s.route("POST /api/files/{id}/cancel", store.Editor, func(c *call) (any, error) { return nil, fileErr(s.files.Cancel(c.id())) })
	s.route("POST /api/files/{id}/keep", store.Editor, func(c *call) (any, error) {
		var b struct{ Keep bool }
		if err := c.read(&b); err != nil {
			return nil, err
		}
		return nil, fileErr(s.files.SetKeep(c.id(), b.Keep))
	})
	raw := func(fn func(string) ([]byte, error)) func(*call) (any, error) {
		return func(c *call) (any, error) {
			b, err := fn(c.id())
			return json.RawMessage(b), fileErr(err)
		}
	}
	s.route("GET /api/files/{id}/spec", store.Viewer, raw(func(id string) ([]byte, error) { return s.files.Spec(id) }))
	s.route("GET /api/files/{id}/summary", store.Viewer, raw(func(id string) ([]byte, error) { return s.files.Summary(id) }))
	s.route("GET /api/files/{id}/download/{name}", store.Viewer, s.downloadFile)
	s.route("GET /api/files/{id}/zip", store.Viewer, s.zipFiles)
}

var fileTypes = map[string]string{".csv": "text/csv; charset=utf-8", ".xls": "application/vnd.ms-excel", ".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"}

func (s *Server) downloadFile(c *call) (any, error) {
	name := c.r.PathValue("name")
	f, err := s.files.Open(c.id(), name)
	if err != nil {
		return nil, fileErr(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	c.sent = true
	c.w.Header().Set("Content-Type", fileTypes[filepath.Ext(name)])
	c.w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	http.ServeContent(c.w, c.r, name, st.ModTime(), f)
	return nil, nil
}

func (s *Server) zipFiles(c *call) (any, error) {
	j, err := s.files.Get(c.id())
	if err != nil {
		return nil, fileErr(err)
	}
	if j.Expired || len(j.Files) == 0 || j.Finished == nil {
		return nil, store.ErrNotFound
	}
	c.sent = true
	c.w.Header().Set("Content-Type", "application/zip")
	c.w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": j.Name + ".zip"}))
	z := zip.NewWriter(c.w)
	z.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) { return flate.NewWriter(w, flate.BestSpeed) })
	add := func(f files.File) error {
		src, err := s.files.Open(j.ID, f.Name)
		if err != nil {
			return err
		}
		defer src.Close()
		h := &zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: *j.Finished}
		if f.Format == "xlsx" {
			h.Method = zip.Store // compressed already
		}
		dst, err := z.CreateHeader(h)
		if err == nil {
			_, err = io.Copy(dst, src)
		}
		return err
	}
	for _, f := range j.Files {
		if err := add(f); err != nil {
			s.cfg.Log("the zip of " + j.Name + " stopped: " + err.Error())
			panic(http.ErrAbortHandler) // a broken download is noticed, an incomplete archive is not
		}
	}
	if z.Close() != nil {
		panic(http.ErrAbortHandler)
	}
	return nil, nil
}

/* ----------------------------------------------------- numbers as test data */

// rows makes the rows of a generator definition available to load tests, without keeping them in memory.
type rows struct {
	g     *gen.Generator
	heads []string
	pool  sync.Pool
}

func readSpec(b []byte) (*gen.Spec, error) {
	v := &gen.Spec{}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields() // a misspelt setting should not be ignored silently
	if err := d.Decode(v); err != nil {
		return nil, model.Errf(400, "Number generator: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	return v, nil
}

func newRows(v *gen.Spec) (*rows, error) {
	if err := v.Normalize(maxNumbers); err != nil {
		return nil, model.Errf(400, "Number generator: %s", err)
	}
	g, err := gen.New(v)
	if err != nil {
		return nil, model.Errf(400, "Number generator: %s", err)
	}
	return &rows{g: g, heads: g.Headers(), pool: sync.Pool{New: func() any { return new(gen.Row) }}}, nil
}

func (r *rows) Len() int64 { return r.g.Rows() }

func (r *rows) Row(i int64) map[string]any {
	x := r.pool.Get().(*gen.Row)
	defer r.pool.Put(x)
	r.g.Row(i, x)
	m := make(map[string]any, len(x.Cells)+3)
	names := []string{"number", "text", "templateId"} // work for every definition, whatever its columns are called
	if r.g.Spec.Layout != "message" {
		names = names[:1]
	}
	for k, c := range x.Cells {
		v := string(c)
		if k < len(names) {
			m[names[k]] = v
		}
		m[r.heads[k]] = v
	}
	return m
}

// dataRows prepares generated data of a load test. The definition gets its seed here, so that the result can be repeated.
func dataRows(cfg *model.RunConfig) (load.Source, error) {
	if len(cfg.Data.Generator) == 0 || string(cfg.Data.Generator) == "null" {
		return nil, nil
	}
	v, err := readSpec(cfg.Data.Generator)
	if err != nil {
		return nil, err
	}
	r, err := newRows(v)
	if err != nil {
		return nil, err
	}
	kept := *v
	kept.Exclude = nil // may be long and contain numbers of real people
	cfg.Data.Generator = body(kept)
	return r, nil
}
