// Package files queues generation jobs, writes their files and cleans up after them.
package files

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"apistorm/internal/gen"
	"apistorm/internal/sheet"
)

type Config struct {
	DataDir   string // job records, presets
	OutputDir string // generated files
	MaxCount  int64
	Retention time.Duration // 0 keeps files forever
	MinFree   int64         // bytes to leave free on the disk
	Parallel  int
	Log       func(string)
	Changed   func() // a job started, ended or was deleted
}

const (
	Queued    = "queued"
	Running   = "running"
	Done      = "done"
	Failed    = "failed"
	Cancelled = "cancelled"

	maxQueued  = 50
	maxHistory = 200
)

type File struct {
	Name   string `json:"name"`
	Kind   string `json:"kind,omitempty"` // empty for the campaign, else opt_out, blacklist, issues or expected
	Format string `json:"format"`
	Size   int64  `json:"size"`
	Rows   int64  `json:"rows"`
}

type Job struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Status   string     `json:"status"`
	Error    string     `json:"error,omitempty"`
	Count    int64      `json:"count"`
	Layout   string     `json:"layout"`
	Formats  []string   `json:"formats"`
	Seed     int64      `json:"seed"`
	Dir      string     `json:"dir"` // relative to the output root
	OwnDir   bool       `json:"own_dir"`
	Created  time.Time  `json:"created"`
	Started  *time.Time `json:"started,omitempty"`
	Finished *time.Time `json:"finished,omitempty"`
	Expires  *time.Time `json:"expires,omitempty"`
	Keep     bool       `json:"keep"`
	Expired  bool       `json:"expired"` // files were cleaned up
	Files    []File     `json:"files"`
	Bytes    int64      `json:"bytes"`
	Warnings []string   `json:"warnings,omitempty"`
	Progress float64    `json:"progress"`

	written *atomic.Int64
	total   int64 // rows in all files
	cancel  context.CancelFunc
}

// Problem is an error caused by the request rather than the server.
type Problem struct{ Err error }

func (p Problem) Error() string { return p.Err.Error() }
func (p Problem) Unwrap() error { return p.Err }

func problem(err error) error {
	if err == nil {
		return nil
	}
	return Problem{err}
}

var ErrNotFound = errors.New("not found")

type Manager struct {
	cfg    Config
	root   *os.Root // confines every file operation to the output directory
	mu     sync.Mutex
	jobs   []*Job // oldest first
	wake   chan struct{}
	saveMu sync.Mutex // one job at a time picks names and moves files into place
}

func NewManager(cfg Config) (*Manager, error) {
	var err error
	if cfg.OutputDir, err = filepath.Abs(cfg.OutputDir); err != nil {
		return nil, err
	}
	for _, d := range []string{filepath.Join(cfg.DataDir, "jobs"), cfg.OutputDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(cfg.OutputDir)
	if err != nil {
		return nil, err
	}
	if cfg.Log == nil {
		cfg.Log = func(string) {}
	}
	if cfg.Changed == nil {
		cfg.Changed = func() {}
	}
	m := &Manager{cfg: cfg, root: root, wake: make(chan struct{}, max(1, cfg.Parallel))}
	return m, m.load()
}

func (m *Manager) Config() Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

func (m *Manager) logf(f string, a ...any) { m.cfg.Log(fmt.Sprintf(f, a...)) }

// SetRetention changes how long files are kept, also those that exist.
func (m *Manager) SetRetention(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.Retention == d {
		return
	}
	m.cfg.Retention = d
	for _, j := range m.jobs {
		if !j.Expired {
			m.setExpiry(j)
			m.save(j)
		}
	}
}

// Usage is the number of finished jobs with files and their size.
func (m *Manager) Usage() (n, bytes int64, oldest time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.Status == Done && !j.Expired {
			n, bytes = n+1, bytes+j.Bytes
			if oldest.IsZero() || j.Created.Before(oldest) {
				oldest = j.Created
			}
		}
	}
	return n, bytes, oldest
}

// DeleteOlder removes ended jobs that nobody wants to keep. With dry set it only counts them.
func (m *Manager) DeleteOlder(before time.Time, dry bool) (n int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range slices.Clone(m.jobs) {
		if j.Status != Queued && j.Status != Running && !j.Keep && j.Created.Before(before) {
			if n++; !dry {
				m.forget(j)
			}
		}
	}
	return n
}

func (m *Manager) jobPath(id, ext string) string {
	return filepath.Join(m.cfg.DataDir, "jobs", id+ext)
}

func (m *Manager) load() error {
	entries, err := os.ReadDir(filepath.Join(m.cfg.DataDir, "jobs"))
	if err != nil {
		return err
	}
	for _, e := range entries {
		id, isJSON := strings.CutSuffix(e.Name(), ".json")
		if !isJSON || strings.Contains(id, ".") { // <id>.spec.json and <id>.summary.json are not records
			continue
		}
		b, err := os.ReadFile(filepath.Join(m.cfg.DataDir, "jobs", e.Name()))
		j := &Job{}
		if err == nil {
			err = json.Unmarshal(b, j)
		}
		if err != nil || j.ID == "" {
			m.logf("skipping unreadable job record %s: %v", e.Name(), err)
			continue
		}
		if j.Status == Queued || j.Status == Running {
			m.root.RemoveAll(path.Join(j.Dir, tempName(j.ID)))
			if j.OwnDir {
				m.root.RemoveAll(j.Dir)
			}
			now := time.Now()
			j.Status, j.Error, j.Finished = Failed, "the server restarted before this job finished", &now
			m.save(j)
		}
		m.jobs = append(m.jobs, j)
	}
	slices.SortFunc(m.jobs, func(a, b *Job) int { return a.Created.Compare(b.Created) })
	return nil
}

func (m *Manager) save(j *Job) {
	defer m.cfg.Changed()
	b, _ := json.MarshalIndent(j, "", " ")
	if err := WriteFile(m.jobPath(j.ID, ".json"), b, 0o600); err != nil {
		m.logf("saving job %s: %v", j.ID, err)
	}
}

// WriteFile replaces a file in one step, so a crash cannot leave half of it.
func WriteFile(name string, b []byte, mode os.FileMode) error {
	tmp := name + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

// Run processes the queue and cleans up expired files until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range max(1, m.cfg.Parallel) {
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-m.wake:
					for j, jctx := m.next(ctx); j != nil; j, jctx = m.next(ctx) {
						m.process(ctx, jctx, j)
					}
				}
			}
		})
	}
	wg.Go(func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			m.cleanup(time.Now())
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
	wg.Wait()
}

// next claims the oldest waiting job.
func (m *Manager) next(parent context.Context) (*Job, context.Context) {
	if parent.Err() != nil {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.Status == Queued {
			now := time.Now()
			ctx, cancel := context.WithCancel(parent)
			j.Status, j.Started, j.cancel = Running, &now, cancel
			m.save(j)
			return j, ctx
		}
	}
	return nil, nil
}

func (m *Manager) prepare(s *gen.Spec) (*gen.Generator, []FormatPlan, error) {
	if err := s.Normalize(m.cfg.MaxCount); err != nil {
		return nil, nil, problem(err)
	}
	if _, err := cleanName(s.FileName, time.Now()); err != nil {
		return nil, nil, problem(err)
	}
	if _, err := cleanDir(s.SaveDir, m.cfg.OutputDir); err != nil {
		return nil, nil, problem(err)
	}
	g, err := gen.New(s)
	if err != nil {
		return nil, nil, problem(err)
	}
	p, err := plan(g, m.cfg.OutputDir)
	return g, p, problem(err)
}

func (m *Manager) fits(plans []FormatPlan) (need, free int64, ok bool) {
	for _, p := range plans {
		need += p.Bytes
	}
	free, known := freeBytes(m.cfg.OutputDir)
	return need, free, !known || need+need/20+m.cfg.MinFree <= free
}

func (m *Manager) Preview(s *gen.Spec) (*Preview, error) {
	g, plans, err := m.prepare(s)
	if err != nil {
		return nil, err
	}
	p := &Preview{Headers: g.Headers(), Problems: g.Problems(), Warnings: g.Warnings, Lists: g.Lists(), Capacity: g.Capacity, Seed: s.Seed, Files: plans, Issues: []gen.Issue{}}
	var r gen.Row
	for i := range min(s.Count, 10) {
		g.Row(i, &r)
		row := make([]string, len(r.Cells))
		for k, c := range r.Cells {
			row[k] = clip(string(c))
		}
		p.Rows = append(p.Rows, row)
		if s.Layout == "message" {
			p.SMS = append(p.SMS, gen.SMS(r.Cells[1]))
		}
	}
	if s.Layout == "message" {
		p.SMSParts = smsParts(g)
	}
	stop := errors.New("enough")
	g.EachIssue(func(is gen.Issue) error {
		if len(p.Issues) == 8 {
			return stop
		}
		is.Value = clip(is.Value)
		p.Issues = append(p.Issues, is)
		return nil
	})
	p.Bytes, p.FreeBytes, p.Fits = m.fits(plans)
	return p, nil
}

func clip(s string) string {
	r := []rune(s)
	if len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}

func tooBig(need, free int64) error {
	return fmt.Errorf("not enough disk space: about %d MB needed, %d MB free", need>>20, free>>20)
}

func (m *Manager) Submit(s *gen.Spec) (Job, error) {
	g, plans, err := m.prepare(s)
	if err != nil {
		return Job{}, err
	}
	if need, free, ok := m.fits(plans); !ok {
		return Job{}, problem(tooBig(need, free))
	}
	now := time.Now()
	name, _ := cleanName(s.FileName, now)
	dir, _ := cleanDir(s.SaveDir, m.cfg.OutputDir)
	var b [3]byte
	rand.Read(b[:])
	j := &Job{ID: now.Format("20060102-150405-") + hex.EncodeToString(b[:]), Name: name, Status: Queued, Count: s.Count, Layout: s.Layout,
		Formats: s.Formats, Seed: s.Seed, Dir: dir, Created: now, Files: []File{}, Warnings: g.Warnings, written: new(atomic.Int64)}
	for _, p := range plans {
		j.total += p.Rows
	}
	if dir == "" {
		j.Dir, j.OwnDir = j.ID, true
	}
	spec, err := json.Marshal(s)
	if err != nil {
		return Job{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	waiting := 0
	for _, x := range m.jobs {
		if x.Status == Queued {
			waiting++
		}
	}
	if waiting >= maxQueued {
		return Job{}, problem(fmt.Errorf("%d jobs are already waiting; try again later", waiting))
	}
	if err := WriteFile(m.jobPath(j.ID, ".spec.json"), spec, 0o600); err != nil {
		return Job{}, err
	}
	m.jobs = append(m.jobs, j)
	m.save(j)
	select {
	case m.wake <- struct{}{}:
	default: // the workers already have a reason to look at the queue
	}
	return j.view(), nil
}

func (j *Job) view() Job {
	v := *j
	if j.written != nil && j.Status == Running && j.total > 0 {
		v.Progress = float64(j.written.Load()) / float64(j.total)
	} else if j.Status == Done {
		v.Progress = 1
	}
	return v
}

func (m *Manager) List() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Job, 0, len(m.jobs))
	for _, j := range slices.Backward(m.jobs) {
		out = append(out, j.view())
	}
	return out
}

func (m *Manager) find(id string) *Job {
	for _, j := range m.jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

func (m *Manager) Get(id string) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.find(id); j != nil {
		return j.view(), nil
	}
	return Job{}, ErrNotFound
}

func (m *Manager) Spec(id string) ([]byte, error) {
	if _, err := m.Get(id); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(m.jobPath(id, ".spec.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return b, err
}

// Summary returns the expected results of a finished job.
func (m *Manager) Summary(id string) ([]byte, error) {
	if _, err := m.Get(id); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(m.jobPath(id, ".summary.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return b, err
}

func (m *Manager) Cancel(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.find(id)
	if j == nil {
		return ErrNotFound
	}
	switch j.Status {
	case Queued:
		now := time.Now()
		j.Status, j.Finished = Cancelled, &now
		m.save(j)
	case Running:
		j.cancel()
	default:
		return problem(errors.New("this job has already finished"))
	}
	return nil
}

func (m *Manager) SetKeep(id string, keep bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.find(id)
	if j == nil {
		return ErrNotFound
	}
	if j.Expired {
		return problem(errors.New("the files of this job are already deleted"))
	}
	j.Keep = keep
	m.setExpiry(j)
	m.save(j)
	return nil
}

func (m *Manager) setExpiry(j *Job) {
	j.Expires = nil
	if j.Status == Done && !j.Keep && m.cfg.Retention > 0 {
		t := j.Finished.Add(m.cfg.Retention)
		j.Expires = &t
	}
}

// Delete removes a finished job and the files it created.
func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.find(id)
	if j == nil {
		return ErrNotFound
	}
	if j.Status == Queued || j.Status == Running {
		return problem(errors.New("cancel this job before deleting it"))
	}
	m.forget(j)
	return nil
}

func (m *Manager) forget(j *Job) {
	m.removeFiles(j)
	os.Remove(m.jobPath(j.ID, ".json"))
	os.Remove(m.jobPath(j.ID, ".spec.json"))
	os.Remove(m.jobPath(j.ID, ".summary.json"))
	m.jobs = slices.DeleteFunc(m.jobs, func(x *Job) bool { return x == j })
}

func (m *Manager) removeFiles(j *Job) {
	if j.Expired {
		return
	}
	for _, f := range j.Files {
		if err := m.root.Remove(path.Join(j.Dir, f.Name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			m.logf("job %s: removing %s: %v", j.ID, f.Name, err)
		}
	}
	m.removeOwnDir(j)
}

// removeOwnDir deletes the folder made for a job. It only succeeds when the folder is empty,
// and folders chosen by a user are never touched.
func (m *Manager) removeOwnDir(j *Job) {
	if j.OwnDir {
		m.root.Remove(j.Dir)
	}
}

func (m *Manager) cleanup(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.Status == Done && !j.Expired && !j.Keep && m.cfg.Retention > 0 && now.After(j.Finished.Add(m.cfg.Retention)) {
			m.logf("job %s: deleting expired files", j.ID)
			m.removeFiles(j)
			j.Expired = true
			m.save(j)
		}
	}
	// Records without files are only history, so the oldest go first when there are many.
	extra := len(m.jobs) - maxHistory
	for _, j := range slices.Clone(m.jobs) {
		if extra <= 0 {
			break
		}
		if j.Expired || j.Status == Failed || j.Status == Cancelled {
			m.forget(j)
			extra--
		}
	}
}

// Open returns one of a job's files.
func (m *Manager) Open(id, name string) (*os.File, error) {
	j, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	if j.Expired || !slices.ContainsFunc(j.Files, func(f File) bool { return f.Name == name }) {
		return nil, ErrNotFound
	}
	f, err := m.root.Open(path.Join(j.Dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound // deleted outside the app
	}
	return f, err
}

func tempName(id string) string { return ".tmp-" + id }

func (m *Manager) process(parent, ctx context.Context, j *Job) {
	defer j.cancel()
	start := time.Now()

	files, err := m.generate(ctx, j)

	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	j.Finished = &now
	switch {
	case err == nil:
		j.Status, j.Files = Done, files
		for _, f := range files {
			j.Bytes += f.Size
		}
		m.setExpiry(j)
		m.logf("job %s: %d rows, %d files, %d bytes in %s", j.ID, j.Count, len(files), j.Bytes, time.Since(start).Round(time.Millisecond))
	case errors.Is(err, context.Canceled) && parent.Err() == nil:
		j.Status = Cancelled
	case parent.Err() != nil:
		j.Status, j.Error = Failed, "the server stopped before this job finished"
	default:
		j.Status, j.Error = Failed, err.Error()
		m.logf("job %s failed: %v", j.ID, err)
	}
	m.save(j)
}

func (m *Manager) generate(ctx context.Context, j *Job) (files []File, err error) {
	b, err := os.ReadFile(m.jobPath(j.ID, ".spec.json"))
	if err != nil {
		return nil, err
	}
	var s gen.Spec
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	g, plans, err := m.prepare(&s)
	if err != nil {
		return nil, err
	}
	if need, free, ok := m.fits(plans); !ok { // other jobs may have used the space since
		return nil, tooBig(need, free)
	}
	// Files are built in a hidden folder and moved into place at the end, so the save
	// directory never holds half-written files.
	tmp := path.Join(j.Dir, tempName(j.ID))
	defer func() {
		m.root.RemoveAll(tmp)
		if err != nil {
			m.removeOwnDir(j)
		}
	}()
	if err := m.root.MkdirAll(tmp, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create the save directory: %w", err)
	}

	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var stats *gen.Stats
	if s.HasSummary() {
		stats = g.NewStats()
	}
	parts := make([][]File, len(plans))
	var wg sync.WaitGroup
	for i, p := range plans { // rows depend only on their index, so formats can run side by side
		var count *gen.Stats
		if i == 0 { // every format holds the same rows, so counting one is enough
			count = stats
		}
		wg.Go(func() {
			var err error
			if parts[i], err = m.writeFormat(ctx, g, p, tmp, j.written, count); err != nil {
				stop(err)
			}
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	files = slices.Concat(parts...)
	issues, err := m.writeIssues(ctx, g, tmp)
	if err != nil {
		return nil, err
	}
	files = append(files, issues...)
	if stats != nil {
		f, err := m.writeSummary(j.ID, stats.Groups(), tmp)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, m.publish(j, tmp, files)
}

// suffix is the part of a file name after the base: "_001.xlsx" or ".xlsx".
func suffix(format string, i, total int64) string {
	if total == 1 {
		return "." + format
	}
	return fmt.Sprintf("_%0*d.%s", max(3, len(strconv.FormatInt(total, 10))), i+1, format)
}

var listSuffix = map[string]string{gen.OptOut: "_optout", gen.Blacklist: "_blacklist"}

func (m *Manager) writeFormat(ctx context.Context, g *gen.Generator, p FormatPlan, tmp string, written *atomic.Int64, stats *gen.Stats) ([]File, error) {
	var files []File
	row, fill := gen.Row{Stats: stats}, source(g, p.list)
	next := int64(0)
	for i := range p.Files {
		end := p.Rows
		if p.RowsPerFile > 0 {
			end = min(end, next+p.RowsPerFile)
		}
		f := File{Name: listSuffix[p.Kind] + suffix(p.Format, i, p.Files), Kind: p.Kind, Format: p.Format, Rows: end - next}
		size, err := m.create(path.Join(tmp, f.Name), func(w io.Writer) error {
			sw, err := sheet.New(p.Format, w, sheetOptions(g, p.list, filepath.Join(m.cfg.OutputDir, tmp)))
			if err != nil {
				return err
			}
			for next < end {
				if err := context.Cause(ctx); err != nil {
					return err
				}
				batch := min(end, next+4096)
				for r := next; r < batch; r++ {
					fill(r, &row)
					if err := sw.Write(row.Cells); err != nil {
						return err
					}
				}
				written.Add(batch - next)
				next = batch
			}
			return sw.Close()
		})
		if err != nil {
			return nil, err
		}
		f.Size = size
		files = append(files, f)
	}
	return files, nil
}

func (m *Manager) create(name string, fill func(io.Writer) error) (int64, error) {
	f, err := m.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	w := bufio.NewWriterSize(f, 256<<10)
	if err := fill(w); err != nil {
		return 0, err
	}
	if err := w.Flush(); err != nil {
		return 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), f.Close()
}

// writeIssues lists every deliberate problem, so a tester knows what the app should have caught.
func (m *Manager) writeIssues(ctx context.Context, g *gen.Generator, tmp string) ([]File, error) {
	f := File{Name: "_issues.csv", Kind: "issues", Format: "issues"}
	for _, n := range g.Problems() {
		f.Rows += n
	}
	if f.Rows == 0 {
		return nil, nil
	}
	size, err := m.create(path.Join(tmp, f.Name), func(w io.Writer) error {
		c := csv.NewWriter(w)
		c.Write([]string{"row", "issue", "column", "value", "duplicate_of_row"})
		n := 0
		if err := g.EachIssue(func(is gen.Issue) error {
			if n++; n%4096 == 0 && ctx.Err() != nil {
				return context.Cause(ctx)
			}
			dup := ""
			if is.DuplicateOf > 0 {
				dup = strconv.FormatInt(is.DuplicateOf, 10)
			}
			return c.Write([]string{strconv.FormatInt(is.Row, 10), is.Kind, is.Column, is.Value, dup})
		}); err != nil {
			return err
		}
		c.Flush()
		return c.Error()
	})
	f.Size = size
	return []File{f}, err
}

// writeSummary saves the expected results as a CSV next to the campaign, and as JSON for the API.
func (m *Manager) writeSummary(id string, groups []gen.Group, tmp string) (File, error) {
	f := File{Name: "_expected.csv", Kind: "expected", Format: "expected", Rows: int64(len(groups))}
	b, err := json.Marshal(map[string]any{"groups": groups})
	if err != nil {
		return f, err
	}
	if err := WriteFile(m.jobPath(id, ".summary.json"), b, 0o600); err != nil {
		return f, err
	}
	f.Size, err = m.create(path.Join(tmp, f.Name), func(w io.Writer) error {
		c := csv.NewWriter(w)
		c.Write([]string{"group", "item", "rows", "valid", "invalid", "duplicate", "blank", "opted_out", "blacklisted", "to_send", "to_send_bad_content", "sms_parts"})
		for _, g := range groups {
			row := append(make([]string, 0, 12), g.Group, g.Item, strconv.FormatInt(g.Rows, 10))
			if n := g.Counts; n != nil {
				for _, v := range []int64{n.Valid, n.Invalid, n.Duplicate, n.Blank, n.OptedOut, n.Blacklisted, n.ToSend, n.BadContent} {
					row = append(row, strconv.FormatInt(v, 10))
				}
				if n.SMSParts != nil {
					row = append(row, strconv.FormatInt(*n.SMSParts, 10))
				}
			}
			c.Write(row[:12]) // the rest stays empty
		}
		c.Flush()
		return c.Error()
	})
	return f, err
}

// publish picks a base name that is not in use and moves the files into the save directory.
func (m *Manager) publish(j *Job, tmp string, files []File) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	base := j.Name
	taken := func() bool {
		return slices.ContainsFunc(files, func(f File) bool {
			_, err := m.root.Lstat(path.Join(j.Dir, base+f.Name))
			return err == nil
		})
	}
	for n := 2; taken(); n++ {
		base = fmt.Sprintf("%s-%d", j.Name, n)
	}
	for i := range files {
		from, to := path.Join(tmp, files[i].Name), path.Join(j.Dir, base+files[i].Name)
		if err := m.root.Rename(from, to); err != nil {
			for _, f := range files[:i] {
				m.root.Remove(path.Join(j.Dir, f.Name))
			}
			return fmt.Errorf("moving files into the save directory: %w", err)
		}
		files[i].Name = base + files[i].Name
	}
	return nil
}

// Close releases the folder.
func (m *Manager) Close() { m.root.Close() }

// Output is a file that something else writes, for example the messages of a load test. It is listed, kept and cleaned up like the others.
type Output struct {
	m *Manager
	j *Job
	f *os.File
	w *bufio.Writer
}

func (m *Manager) Create(name, layout string) (*Output, error) {
	now := time.Now()
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>|`, r) || r < ' ' {
			return '_'
		}
		return r
	}, name))
	name = strings.TrimLeft(name, ".")
	if r := []rune(name); len(r) > 80 {
		name = string(r[:80])
	}
	if name == "" {
		name = "messages"
	}
	var b [3]byte
	rand.Read(b[:])
	id := now.Format("20060102-150405-") + hex.EncodeToString(b[:])
	j := &Job{ID: id, Name: name, Status: Running, Layout: layout, Formats: []string{"csv"}, Dir: id, OwnDir: true, Created: now, Started: &now, Files: []File{}, written: new(atomic.Int64), cancel: func() {}}
	if _, free, ok := m.fits(nil); !ok {
		return nil, problem(tooBig(0, free))
	}
	if err := m.root.MkdirAll(j.Dir, 0o700); err != nil {
		return nil, err
	}
	f, err := m.root.OpenFile(path.Join(j.Dir, name+".csv"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.jobs = append(m.jobs, j)
	m.save(j)
	m.mu.Unlock()
	return &Output{m: m, j: j, f: f, w: bufio.NewWriterSize(f, 256<<10)}, nil
}

func (o *Output) ID() string                  { return o.j.ID }
func (o *Output) Write(p []byte) (int, error) { return o.w.Write(p) }

// Close ends the file. An empty one is removed.
func (o *Output) Close(rows int64, problem error) {
	err := errors.Join(problem, o.w.Flush())
	st, serr := o.f.Stat()
	err = errors.Join(err, serr, o.f.Close())
	m, j := o.m, o.j
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	j.Finished, j.Status, j.Count = &now, Done, rows
	if st != nil {
		j.Bytes = st.Size()
		j.Files = []File{{Name: j.Name + ".csv", Format: "csv", Size: st.Size(), Rows: rows}}
	}
	if rows == 0 && err == nil {
		m.forget(j)
		m.cfg.Changed()
		return
	}
	if err != nil {
		j.Error = "not everything was written: " + err.Error()
	}
	m.setExpiry(j)
	m.save(j)
}
