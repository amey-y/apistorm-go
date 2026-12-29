package server

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"apistorm/internal/store"
)

// traffic counts requests per second and source for the last 15 minutes: load tests, received callbacks and mock servers.
type traffic struct {
	mu sync.Mutex
	m  map[string]*flow
}

const keptSeconds = 900

type flow struct {
	total, failed int64 // since the last reset
	status        map[int]int64
	ever          map[int]int64 // never reset: for Prometheus
	peak          int64
	since         time.Time
	now, bad      int64 // of the second that is not over yet
	per, perBad   []int64
	at            int64 // unix time of the last entry of per
}

func newTraffic() *traffic { return &traffic{m: map[string]*flow{}} }

func newFlow() *flow {
	return &flow{status: map[int]int64{}, ever: map[int]int64{}, since: time.Now()}
}

func (t *traffic) add(source string, status int, n int64) {
	if n == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.m[source]
	if f == nil {
		f = newFlow()
		t.m[source] = f
	}
	f.total, f.now = f.total+n, f.now+n
	f.status[status] += n
	f.ever[status] += n
	if status == 0 || status >= 400 {
		f.failed, f.bad = f.failed+n, f.bad+n
	}
}

func (t *traffic) forget(source string) { t.mu.Lock(); delete(t.m, source); t.mu.Unlock() }

func (t *traffic) reset(source string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, f := range t.m {
		if source == "" || k == source {
			x := newFlow()
			x.ever, x.at = f.ever, f.at
			t.m[k] = x
		}
	}
}

type flowView struct {
	Source string        `json:"source"`
	Name   string        `json:"name"`
	RPS    int64         `json:"rps"`
	Failed int64         `json:"failedRps"`
	Peak   int64         `json:"peak"`
	Total  int64         `json:"total"`
	Bad    int64         `json:"failed"`
	Since  time.Time     `json:"since"`
	Status map[int]int64 `json:"status"`
	At     int64         `json:"at"`        // time of the last second
	Per    []int64       `json:"perSecond"` // the oldest first
	PerBad []int64       `json:"perSecondFailed"`
}

func (f *flow) view(source string, seconds int) flowView {
	v := flowView{Source: source, Peak: f.peak, Total: f.total, Bad: f.failed, Since: f.since, Status: maps.Clone(f.status), At: f.at, Per: []int64{}, PerBad: []int64{}}
	if n := len(f.per); n > 0 {
		v.RPS, v.Failed = f.per[n-1], f.perBad[n-1]
		from := max(0, n-seconds)
		v.Per, v.PerBad = slices.Clone(f.per[from:]), slices.Clone(f.perBad[from:])
	}
	return v
}

// tick ends a second and returns the sources that had traffic in the last ones.
func (t *traffic) tick(now time.Time) []flowView {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := []flowView{}
	for k, f := range t.m {
		if f.now == 0 && len(f.per) > 0 && f.total == 0 {
			f.at = now.Unix()
			continue
		}
		f.per, f.perBad = append(f.per, f.now), append(f.perBad, f.bad)
		if n := len(f.per) - keptSeconds; n > 0 {
			f.per, f.perBad = f.per[n:], f.perBad[n:]
		}
		f.peak = max(f.peak, f.now)
		busy := f.now > 0 || len(f.per) > 1 && f.per[len(f.per)-2] > 0 // one more event shows the return to 0
		f.now, f.bad, f.at = 0, 0, now.Unix()
		if busy {
			out = append(out, f.view(k, 1))
		}
	}
	return out
}

func (t *traffic) views(seconds int) []flowView {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := []flowView{}
	for _, k := range slices.Sorted(maps.Keys(t.m)) {
		out = append(out, t.m[k].view(k, seconds))
	}
	return out
}

func (s *Server) trafficLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.life.Done():
			return
		case now := <-t.C:
			s.runs.forward()
			if l := s.traffic.tick(now); len(l) > 0 {
				s.hub.emit("", "traffic", ok{"flows": s.named(l)})
			}
		}
	}
}

func (s *Server) named(l []flowView) []flowView {
	names := map[string]string{"load": "Load tests", "callbacks": "Received callbacks"}
	for _, m := range s.mockViews() {
		names["mock:"+m.ID] = m.Name
	}
	for _, c := range s.smpp.views() {
		names["smpp:"+c.ID], names["smppin:"+c.ID] = "SMPP "+c.Name, "SMPP "+c.Name+", received"
	}
	for _, c := range s.smpp.centreViews() {
		names["smsc:"+c.ID] = c.Name
	}
	for i := range l {
		if l[i].Name = names[l[i].Source]; l[i].Name == "" {
			_, l[i].Name, _ = strings.Cut(l[i].Source, ":")
		}
	}
	return l
}

func (s *Server) trafficRoutes() {
	s.route("GET /api/traffic", store.Viewer, func(*call) (any, error) { return ok{"flows": s.named(s.traffic.views(keptSeconds))}, nil })
	s.route("POST /api/traffic/reset", store.Editor, func(c *call) (any, error) {
		var b struct{ Source string }
		if err := c.read(&b); err != nil {
			return nil, err
		}
		s.traffic.reset(b.Source)
		s.hub.emit("", "traffic-reset", ok{"source": b.Source})
		return nil, nil
	})
}
