// Package load runs load tests: a fixed rate (open model) or virtual users (closed model).
package load

import (
	"math"

	"apistorm/internal/engine"
)

const (
	subMs  = 100 // buckets of 0.01 ms below 1 ms
	size   = subMs + 1800
	logged = 0.00995033085316808 // ln(1.01): buckets of 1 % above 1 ms
)

// Histogram counts durations with about 1 % precision and constant memory.
type Histogram struct {
	b        [size]uint32
	count    int64
	sum      float64
	min, max float64
}

func index(ms float64) int {
	if ms < 1 {
		return max(0, int(ms*100))
	}
	return min(size-1, subMs+int(math.Log(ms)/logged))
}

func value(i int) float64 {
	if i < subMs {
		return (float64(i) + 0.5) / 100
	}
	return math.Exp((float64(i-subMs) + 0.5) * logged)
}

func (h *Histogram) Add(ms float64) {
	h.b[index(ms)]++
	if h.count == 0 || ms < h.min {
		h.min = ms
	}
	h.max = max(h.max, ms)
	h.count++
	h.sum += ms
}

func r2(f float64) float64 { return math.Round(f*100) / 100 }

func p2(f float64) *float64 { f = r2(f); return &f }

// Percentiles returns one value per wanted percentile, in rising order, or nil without data.
func (h *Histogram) Percentiles(ps ...float64) []*float64 {
	out := make([]*float64, len(ps))
	if h == nil || h.count == 0 {
		return out
	}
	i, acc := -1, int64(0)
	for k, p := range ps {
		want := max(1, int64(math.Ceil(p/100*float64(h.count))))
		for acc < want && i < size-1 {
			i++
			acc += int64(h.b[i])
		}
		out[k] = p2(min(h.max, max(h.min, value(i))))
	}
	return out
}

type Latency struct {
	Count int64    `json:"count"`
	Min   *float64 `json:"min"`
	Max   *float64 `json:"max"`
	Avg   *float64 `json:"avg"`
	P50   *float64 `json:"p50"`
	P75   *float64 `json:"p75"`
	P90   *float64 `json:"p90"`
	P95   *float64 `json:"p95"`
	P99   *float64 `json:"p99"`
	P999  *float64 `json:"p999"`
}

func (h *Histogram) Summary() Latency {
	if h == nil || h.count == 0 {
		return Latency{}
	}
	p := h.Percentiles(50, 75, 90, 95, 99, 99.9)
	return Latency{h.count, p2(h.min), p2(h.max), p2(h.sum / float64(h.count)), p[0], p[1], p[2], p[3], p[4], p[5]}
}

// Distribution merges the buckets into about n bars: upper bound in ms and count.
func (h *Histogram) Distribution(n int) [][2]float64 {
	out := [][2]float64{}
	if h.count == 0 {
		return out
	}
	lo, hi := index(h.min), index(h.max)
	step := max(1, (hi-lo+n)/n)
	for i := lo; i <= hi; i += step {
		c, end := int64(0), min(i+step-1, hi)
		for j := i; j <= end; j++ {
			c += int64(h.b[j])
		}
		out = append(out, [2]float64{r2(value(end)), float64(c)})
	}
	return out
}

// HeatEdges are the upper bounds in ms of the heatmap rows; the last row is above the last one.
var HeatEdges = []float64{1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000}

// Point is one second of the timeline (or Step seconds in a long test).
type Point struct {
	T          int      `json:"t"`
	Started    float64  `json:"started"`
	Completed  float64  `json:"completed"`
	Failed     float64  `json:"failed"`
	Dropped    float64  `json:"dropped"`
	BytesIn    float64  `json:"bytesIn"`
	BytesOut   float64  `json:"bytesOut"`
	CBReceived float64  `json:"cbReceived"`
	InFlight   int      `json:"inFlight"`
	Target     *float64 `json:"target"`
	S2         float64  `json:"s2"`
	S3         float64  `json:"s3"`
	S4         float64  `json:"s4"`
	S5         float64  `json:"s5"`
	Err        float64  `json:"err"`
	Heat       []int64  `json:"heat"`
	Avg        *float64 `json:"avg"`
	P50        *float64 `json:"p50"`
	P95        *float64 `json:"p95"`
	P99        *float64 `json:"p99"`
	Max        *float64 `json:"max"`
	CBP50      *float64 `json:"cbP50"`
	CBP95      *float64 `json:"cbP95"`
	Partial    bool     `json:"partial,omitempty"`
	n          int      // merged seconds
}

type second struct {
	Point
	lat, cb Histogram
}

func newSecond(t int) *second {
	return &second{Point: Point{T: t, Heat: make([]int64, len(HeatEdges)+1), n: 1}}
}

func (s *second) latency(ms float64) {
	s.lat.Add(ms)
	i := 0
	for i < len(HeatEdges) && ms > HeatEdges[i] {
		i++
	}
	s.Heat[i]++
}

func (s *second) status(code int, failed bool) {
	switch {
	case failed || code == 0:
		s.Err++
	case code < 300:
		s.S2++
	case code < 400:
		s.S3++
	case code < 500:
		s.S4++
	default:
		s.S5++
	}
}

func (s *second) done() Point {
	p := s.lat.Percentiles(50, 95, 99)
	s.P50, s.P95, s.P99 = p[0], p[1], p[2]
	if s.lat.count > 0 {
		s.Avg, s.Max = p2(s.lat.sum/float64(s.lat.count)), p2(s.lat.max)
	}
	c := s.cb.Percentiles(50, 95)
	s.CBP50, s.CBP95 = c[0], c[1]
	return s.Point
}

// merge joins two neighbours of a long timeline: rates become averages, latencies the worst of both.
func merge(a, b Point) Point {
	n := float64(a.n + b.n)
	avg := func(x, y float64) float64 { return r2((x*float64(a.n) + y*float64(b.n)) / n) }
	worst := func(x, y *float64) *float64 {
		if x == nil || y != nil && *y > *x {
			return y
		}
		return x
	}
	for _, f := range [][2]*float64{{&a.Started, &b.Started}, {&a.Completed, &b.Completed}, {&a.Failed, &b.Failed}, {&a.Dropped, &b.Dropped}, {&a.BytesIn, &b.BytesIn}, {&a.BytesOut, &b.BytesOut},
		{&a.CBReceived, &b.CBReceived}, {&a.S2, &b.S2}, {&a.S3, &b.S3}, {&a.S4, &b.S4}, {&a.S5, &b.S5}, {&a.Err, &b.Err}} {
		*f[0] = avg(*f[0], *f[1])
	}
	if a.Target != nil && b.Target != nil {
		a.Target = p2(avg(*a.Target, *b.Target))
	} else {
		a.Target = nil
	}
	heat := make([]int64, len(a.Heat))
	for i := range heat {
		heat[i] = a.Heat[i] + b.Heat[i]
	}
	a.Heat = heat
	a.InFlight = max(a.InFlight, b.InFlight)
	a.Avg, a.P50, a.P95, a.P99, a.Max = worst(a.Avg, b.Avg), worst(a.P50, b.P50), worst(a.P95, b.P95), worst(a.P99, b.P99), worst(a.Max, b.Max)
	a.CBP50, a.CBP95 = worst(a.CBP50, b.CBP50), worst(a.CBP95, b.CBP95)
	a.Partial = a.Partial || b.Partial
	a.n += b.n
	return a
}

type PassFail struct {
	Pass int64 `json:"pass"`
	Fail int64 `json:"fail"`
}

// Metrics are the totals of one request or of the whole run.
type Metrics struct {
	Name          string               `json:"name"`
	Count         int64                `json:"count"`
	Failed        int64                `json:"failed"`
	NetErrors     int64                `json:"netErrors"`
	HTTPErrors    int64                `json:"httpErrors"`
	CheckFailures int64                `json:"checkFailures"`
	ErrorRate     float64              `json:"errorRate"`
	RPS           float64              `json:"rps"`
	Latency       Latency              `json:"latency"`
	Status        map[string]int64     `json:"status"`
	Errors        map[string]int64     `json:"errors"`
	Checks        map[string]*PassFail `json:"checks"`
	BytesIn       int64                `json:"bytesIn"`
	BytesOut      int64                `json:"bytesOut"`
	hist          Histogram
}

func newMetrics(name string) *Metrics {
	return &Metrics{Name: name, Status: map[string]int64{}, Errors: map[string]int64{}, Checks: map[string]*PassFail{}}
}

const maxNames = 200 // different errors or checks; more go into one group

func (m *Metrics) record(status string, res *engine.Response, checks []engine.Check, failed bool) {
	m.Count++
	m.BytesIn += res.BytesIn
	m.BytesOut += res.BytesOut
	m.Status[status]++
	if res.Err != "" {
		m.NetErrors++
		k := cut(res.Err, 160)
		if _, known := m.Errors[k]; !known && len(m.Errors) >= maxNames {
			k = "other errors"
		}
		m.Errors[k]++
	} else {
		m.hist.Add(res.Timings.Total)
		if res.Status >= 400 {
			m.HTTPErrors++
		}
	}
	for _, c := range checks {
		if c.Skipped {
			continue
		}
		x := m.Checks[c.Name]
		if x == nil {
			k := c.Name
			if len(m.Checks) >= maxNames {
				k = "other checks"
			}
			if x = m.Checks[k]; x == nil {
				x = &PassFail{}
				m.Checks[k] = x
			}
		}
		if c.Pass {
			x.Pass++
		} else {
			x.Fail++
			m.CheckFailures++
		}
	}
	if failed {
		m.Failed++
	}
}

// snapshot is a copy that can be sent while the test goes on.
func (m *Metrics) snapshot(seconds float64) *Metrics {
	x := &Metrics{Name: m.Name, Count: m.Count, Failed: m.Failed, NetErrors: m.NetErrors, HTTPErrors: m.HTTPErrors, CheckFailures: m.CheckFailures, BytesIn: m.BytesIn, BytesOut: m.BytesOut,
		Status: make(map[string]int64, len(m.Status)), Errors: make(map[string]int64, len(m.Errors)), Checks: make(map[string]*PassFail, len(m.Checks)), Latency: m.hist.Summary()}
	for k, v := range m.Status {
		x.Status[k] = v
	}
	for k, v := range m.Errors {
		x.Errors[k] = v
	}
	for k, v := range m.Checks {
		c := *v
		x.Checks[k] = &c
	}
	if m.Count > 0 {
		x.ErrorRate = r2(float64(m.Failed) / float64(m.Count) * 100)
	}
	if seconds > 0 {
		x.RPS = r2(float64(m.Count) / seconds)
	}
	return x
}

func cut(s string, n int) string {
	if len(s) > n {
		s = s[:n]
		for len(s) > 0 && s[len(s)-1] >= 0x80 { // do not split a character
			s = s[:len(s)-1]
		}
	}
	return s
}
