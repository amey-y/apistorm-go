package load

import (
	"encoding/xml"
	"fmt"
	"html/template"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

func num(f float64, digits int) string { return strconv.FormatFloat(f, 'f', digits, 64) }

func short(f float64) string {
	switch {
	case f >= 1e6:
		return strings.TrimSuffix(num(f/1e6, 1), ".0") + "M"
	case f >= 10_000:
		return strings.TrimSuffix(num(f/1e3, 1), ".0") + "k"
	case f == math.Trunc(f):
		return num(f, 0)
	}
	return num(f, 1)
}

func millis(f *float64) string {
	switch {
	case f == nil:
		return "–"
	case *f >= 10_000:
		return num(*f/1000, 1) + " s"
	case *f >= 100:
		return num(*f, 0) + " ms"
	}
	return num(*f, 1) + " ms"
}

/* --------------------------------------------------------------------- CSV */

// CSV is the timeline, one line per second.
func (r *Result) CSV() [][]string {
	out := [][]string{{"second", "started", "completed", "failed", "dropped", "target", "inFlight", "avgMs", "p50Ms", "p95Ms", "p99Ms", "maxMs", "status2xx", "status3xx", "status4xx", "status5xx", "networkErrors", "bytesIn", "bytesOut", "callbacks", "callbackP95Ms"}}
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	p := func(v *float64) string {
		if v == nil {
			return ""
		}
		return f(*v)
	}
	for _, x := range r.Timeline {
		out = append(out, []string{strconv.Itoa(x.T), f(x.Started), f(x.Completed), f(x.Failed), f(x.Dropped), p(x.Target), strconv.Itoa(x.InFlight), p(x.Avg), p(x.P50), p(x.P95), p(x.P99), p(x.Max),
			f(x.S2), f(x.S3), f(x.S4), f(x.S5), f(x.Err), f(x.BytesIn), f(x.BytesOut), f(x.CBReceived), p(x.CBP95)})
	}
	return out
}

/* ------------------------------------------------------------------- JUnit */

func (v Verdict) Text() string {
	got := "nothing was measured"
	if v.Actual != nil {
		got = strconv.FormatFloat(*v.Actual, 'f', -1, 64)
	}
	return fmt.Sprintf("%s %s %g (actual: %s)", v.Metric, v.Op, v.Value, got)
}

// JUnit shows every threshold as one test, for CI servers.
func (r *Result) JUnit() ([]byte, error) {
	type message struct {
		Message string `xml:"message,attr"`
	}
	type test struct {
		Name    string   `xml:"name,attr"`
		Class   string   `xml:"classname,attr"`
		Time    string   `xml:"time,attr"`
		Failure *message `xml:"failure"`
	}
	type report struct {
		XMLName  xml.Name `xml:"testsuite"`
		Name     string   `xml:"name,attr"`
		Tests    int      `xml:"tests,attr"`
		Failures int      `xml:"failures,attr"`
		Time     string   `xml:"time,attr"`
		Cases    []test   `xml:"testcase"`
	}
	x := report{Name: r.Name, Time: num(r.ElapsedSec, 3)}
	add := func(name, failure string) {
		t := test{Name: name, Class: "loadtest." + r.Name, Time: num(r.ElapsedSec, 3)}
		if failure != "" {
			t.Failure = &message{failure}
			x.Failures++
		}
		x.Cases = append(x.Cases, t)
	}
	why := ""
	if r.Status != "completed" {
		why = strings.TrimSuffix(r.Status+": "+r.Reason, ": ")
	} else if r.Summary == nil || r.Summary.Count == 0 {
		why = "nothing was sent"
	}
	add("The test ran to its end", why)
	for _, t := range r.Thresholds {
		why := ""
		if !t.Pass {
			why = t.Text()
		}
		add(fmt.Sprintf("%s %s %g", t.Metric, t.Op, t.Value), why)
	}
	x.Tests = len(x.Cases)
	b, err := xml.MarshalIndent(x, "", "  ")
	return append([]byte(xml.Header), b...), err
}

/* -------------------------------------------------------------------- HTML */

type line struct {
	name, color string
	dashed      bool
	get         func(Point) (float64, bool)
}

func always(f func(Point) float64) func(Point) (float64, bool) {
	return func(p Point) (float64, bool) { return f(p), true }
}

func maybe(f func(Point) *float64) func(Point) (float64, bool) {
	return func(p Point) (float64, bool) {
		if v := f(p); v != nil {
			return *v, true
		}
		return 0, false
	}
}

// nice rounds the end of an axis up to a value that divides well.
func nice(v float64) float64 {
	if v <= 0 {
		return 1
	}
	e := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 4, 5, 10} {
		if v <= m*e {
			return m * e
		}
	}
	return 10 * e
}

// graph draws lines over time. Every point has a tooltip, without scripts.
func graph(title, unit string, pts []Point, lines []line) template.HTML {
	const w, h, left, top, bottom = 560.0, 210.0, 44.0, 10.0, 22.0
	esc := template.HTMLEscapeString
	top1, used := 0.0, []line{}
	for _, l := range lines {
		any := false
		for _, p := range pts {
			if v, ok := l.get(p); ok {
				top1, any = math.Max(top1, v), true
			}
		}
		if any {
			used = append(used, l)
		}
	}
	if len(pts) == 0 || len(used) == 0 {
		return ""
	}
	if max := 400; len(pts) > max { // a report needs no more points than pixels
		step := (len(pts) + max - 1) / max
		var few []Point
		for i := 0; i < len(pts); i += step {
			few = append(few, pts[i])
		}
		pts = few
	}
	last := math.Max(float64(pts[len(pts)-1].T), 1)
	first := float64(pts[0].T)
	if first == last {
		first--
	}
	end := nice(top1)
	x := func(t int) float64 { return left + (float64(t)-first)/(last-first)*(w-left-8) }
	y := func(v float64) float64 { return top + (1-v/end)*(h-top-bottom) }
	var sb strings.Builder
	fmt.Fprintf(&sb, `<figure><figcaption><b>%s</b> <span class="muted">%s</span>`, esc(title), esc(unit))
	if len(used) > 1 {
		for _, l := range used {
			dash := ""
			if l.dashed {
				dash = " dashed"
			}
			fmt.Fprintf(&sb, `<span class="key"><i class="swatch%s" style="border-color:var(%s)"></i>%s</span>`, dash, l.color, esc(l.name))
		}
	}
	fmt.Fprintf(&sb, `</figcaption><svg viewBox="0 0 %g %g" role="img" aria-label="%s">`, w, h, esc(title))
	for i := range 5 {
		v := end * float64(i) / 4
		fmt.Fprintf(&sb, `<line class="grid" x1="%g" x2="%g" y1="%.1f" y2="%.1f"/><text x="%g" y="%.1f" text-anchor="end">%s</text>`, left, w-8, y(v), y(v), left-6, y(v)+4, short(v))
	}
	for i := range 5 {
		t := first + (last-first)*float64(i)/4
		fmt.Fprintf(&sb, `<text x="%.1f" y="%g" text-anchor="%s">%s</text>`, left+(w-left-8)*float64(i)/4, h-5, []string{"start", "middle", "middle", "middle", "end"}[i], span(t))
	}
	for _, l := range used {
		dash := ""
		if l.dashed {
			dash = ` stroke-dasharray="5 4"`
		}
		var d strings.Builder
		pen := "M"
		for _, p := range pts {
			v, ok := l.get(p)
			if !ok {
				pen = "M"
				continue
			}
			fmt.Fprintf(&d, "%s%.1f %.1f", pen, x(p.T), y(v))
			if pen = "L"; len(pts) == 1 {
				d.WriteString("h2")
			}
		}
		fmt.Fprintf(&sb, `<path d="%s" style="stroke:var(%s)"%s/>`, d.String(), l.color, dash)
	}
	width := (w - left - 8) / float64(len(pts))
	for _, p := range pts {
		tip := []string{"after " + span(float64(p.T))}
		for _, l := range used {
			if v, ok := l.get(p); ok {
				tip = append(tip, l.name+": "+short(v)+" "+unit)
			}
		}
		fmt.Fprintf(&sb, `<rect class="hit" x="%.1f" y="%g" width="%.1f" height="%g"><title>%s</title></rect>`, x(p.T)-width/2, top, math.Max(width, 1), h-top-bottom, esc(strings.Join(tip, "\n")))
	}
	sb.WriteString("</svg></figure>")
	return template.HTML(sb.String())
}

func span(sec float64) string {
	s := int(math.Round(sec))
	switch {
	case s >= 3600:
		return fmt.Sprintf("%dh %02dm", s/3600, s/60%60)
	case s >= 60:
		return fmt.Sprintf("%dm %02ds", s/60, s%60)
	}
	return fmt.Sprintf("%ds", s)
}

type count struct {
	Name  string
	N     int64
	Share float64
}

func counts(m map[string]int64) []count {
	var all int64
	for _, n := range m {
		all += n
	}
	var out []count
	for k, n := range m {
		if k == "ERR" {
			k = "Network error"
		}
		out = append(out, count{k, n, float64(n) / float64(max(all, 1)) * 100})
	}
	slices.SortFunc(out, func(a, b count) int {
		if a.N != b.N {
			return int(b.N - a.N)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func (r *Result) graphs() []template.HTML {
	var pts []Point
	for _, p := range r.Timeline {
		if !p.Partial {
			pts = append(pts, p)
		}
	}
	if pts == nil { // shorter than a second
		pts = r.Timeline
	}
	list := []template.HTML{
		graph("Throughput", "req/s", pts, []line{{"Completed", "--s1", false, always(func(p Point) float64 { return p.Completed })}, {"Target", "--s2", true, maybe(func(p Point) *float64 { return p.Target })}}),
		graph("Response time", "ms", pts, []line{{"p50", "--s1", false, maybe(func(p Point) *float64 { return p.P50 })}, {"p95", "--s2", false, maybe(func(p Point) *float64 { return p.P95 })}, {"p99", "--s3", false, maybe(func(p Point) *float64 { return p.P99 })}}),
		graph("Failed and dropped", "per s", pts, []line{{"Failed", "--bad", false, always(func(p Point) float64 { return p.Failed })}, {"Dropped", "--s4", true, always(func(p Point) float64 { return p.Dropped })}}),
		graph("In progress", "iterations", pts, []line{{"In progress", "--s1", false, always(func(p Point) float64 { return float64(p.InFlight) })}}),
	}
	if r.Callbacks.Tracked > 0 {
		list = append(list,
			graph("Callbacks received", "per s", pts, []line{{"Callbacks", "--s1", false, always(func(p Point) float64 { return p.CBReceived })}}),
			graph("Time until the callback", "ms", pts, []line{{"p50", "--s1", false, maybe(func(p Point) *float64 { return p.CBP50 })}, {"p95", "--s2", false, maybe(func(p Point) *float64 { return p.CBP95 })}}))
	}
	return slices.DeleteFunc(list, func(h template.HTML) bool { return h == "" })
}

var page = template.Must(template.New("report").Funcs(template.FuncMap{
	"time": func(t time.Time) string { return t.Format("2006-01-02 15:04:05 MST") }, "ms": millis, "span": span,
	"n":      func(v int64) string { return short(float64(v)) },
	"f":      func(v float64) string { return num(v, 1) },
	"pct":    func(v float64) string { return strings.TrimSuffix(num(v, 2), ".00") + "%" },
	"counts": counts,
	"mb":     func(b int64) string { return num(float64(b)/1e6, 2) + " MB" },
}).Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Load test: {{.R.Name}}</title><style>
:root{color-scheme:light dark;--bg:#fcfcfb;--ok:#0a7d0a;--bad:#d03b3b;--line:#8884;--soft:#8881;--s1:#2a78d6;--s2:#eb6834;--s3:#1baf7a;--s4:#eda100}@media(prefers-color-scheme:dark){:root{--bg:#1a1a19;--ok:#4cc54c;--bad:#e66767;--s1:#3987e5;--s2:#d95926;--s3:#199e70;--s4:#c98500}}
body{font:14px/1.5 system-ui,sans-serif;max-width:1200px;margin:24px auto;padding:0 16px;background:var(--bg)}h1{font-size:22px;margin:0}h2{font-size:16px;margin:26px 0 6px}table{border-collapse:collapse;width:100%}th,td{border-bottom:1px solid var(--line);padding:6px 8px;text-align:left;vertical-align:top}.r{text-align:right;font-variant-numeric:tabular-nums}
.ok{color:var(--ok)}.bad{color:var(--bad)}.muted{opacity:.7}.tiles{display:flex;flex-wrap:wrap;gap:10px;margin:16px 0}.tiles div{border:1px solid var(--line);border-radius:8px;padding:8px 14px;min-width:110px}.tiles b{display:block;font-size:20px}
.graphs{display:grid;grid-template-columns:repeat(auto-fit,minmax(420px,1fr));gap:14px}figure{margin:0;border:1px solid var(--line);border-radius:8px;padding:10px;break-inside:avoid}svg{width:100%;height:auto;display:block}svg text{font-size:11px;fill:currentColor;opacity:.75}.grid{stroke:var(--line)}path{fill:none;stroke-width:2;stroke-linejoin:round}.hit{fill:transparent}.hit:hover{fill:var(--soft)}
.key{margin-left:12px;font-size:12px}.swatch{display:inline-block;width:16px;border-top:3px solid;margin-right:5px;vertical-align:middle}.dashed{border-top-style:dashed}pre{background:var(--soft);padding:10px;border-radius:6px;white-space:pre-wrap;word-break:break-word;font:12px/1.45 ui-monospace,monospace;max-height:300px;overflow:auto}details{border:1px solid var(--line);border-radius:8px;margin:8px 0;padding:8px 12px}.scroll{overflow-x:auto}</style>
{{with .R}}<h1>{{.Name}} {{if .Thresholds}}{{if .Passed}}<span class="ok">✔ passed</span>{{else}}<span class="bad">✖ failed</span>{{end}}{{end}}</h1>
<p class="muted">{{time .StartedAt}}, {{span .ElapsedSec}}, {{.Status}}{{if .Reason}} ({{.Reason}}){{end}}{{if .TargetName}}, on {{.TargetName}}{{end}}{{if .Target.Environment}}, environment {{.Target.Environment}}{{end}}{{if .By}}, started by {{.By}}{{end}}{{if .ResetAtSec}}, statistics since a reset{{end}}</p>
<div class="tiles"><div>Requests<b>{{n .Summary.Count}}</b></div><div>Requests per second<b>{{f .Summary.RPS}}</b></div><div>Failed<b {{if .Summary.Failed}}class="bad"{{end}}>{{pct .Summary.ErrorRate}}</b></div><div>p50<b>{{ms .Summary.Latency.P50}}</b></div><div>p95<b>{{ms .Summary.Latency.P95}}</b></div><div>p99<b>{{ms .Summary.Latency.P99}}</b></div><div>Dropped<b>{{n .Live.Dropped}}</b></div>{{if .Callbacks.Tracked}}<div>Callbacks<b>{{n .Callbacks.Received}} of {{n .Callbacks.Tracked}}</b></div><div>Callback p95<b>{{ms .Callbacks.Latency.P95}}</b></div>{{end}}</div>
{{if .Thresholds}}<h2>Thresholds</h2><table><tr><th>Rule<th>Result</tr>{{range .Thresholds}}<tr><td>{{.Text}}<td class="{{if .Pass}}ok{{else}}bad{{end}}">{{if .Pass}}✔ passed{{else}}✖ failed{{end}}</tr>{{end}}</table>{{end}}{{end}}
<h2>Over time</h2><div class="graphs">{{range .Graphs}}{{.}}{{end}}</div>
{{with .R}}<h2>Per request</h2><div class="scroll"><table><tr><th>Request<th class="r">Count<th class="r">Per second<th class="r">Failed<th class="r">Average<th class="r">p50<th class="r">p95<th class="r">p99<th class="r">Max</tr>{{range .PerRequest}}<tr><td>{{.Name}}<td class="r">{{n .Count}}<td class="r">{{f .RPS}}<td class="r{{if .Failed}} bad{{end}}">{{pct .ErrorRate}}<td class="r">{{ms .Latency.Avg}}<td class="r">{{ms .Latency.P50}}<td class="r">{{ms .Latency.P95}}<td class="r">{{ms .Latency.P99}}<td class="r">{{ms .Latency.Max}}</tr>{{end}}</table></div>
<h2>Status codes</h2><table>{{range counts .Summary.Status}}<tr><td>{{.Name}}<td class="r">{{n .N}}<td class="r">{{pct .Share}}</tr>{{end}}</table>
{{if .Callbacks.Statuses}}<h2>Delivery status in the callbacks</h2><table>{{range counts .Callbacks.Statuses}}<tr><td>{{.Name}}<td class="r">{{n .N}}<td class="r">{{pct .Share}}</tr>{{end}}</table>{{end}}
{{if .Summary.Checks}}<h2>Checks</h2><table><tr><th>Check<th class="r">Passed<th class="r">Failed</tr>{{range $k, $v := .Summary.Checks}}<tr><td>{{$k}}<td class="r">{{n $v.Pass}}<td class="r{{if $v.Fail}} bad{{end}}">{{n $v.Fail}}</tr>{{end}}</table>{{end}}
{{if .Summary.Errors}}<h2>Network errors</h2><table>{{range counts .Summary.Errors}}<tr><td>{{.Name}}<td class="r">{{n .N}}</tr>{{end}}</table>{{end}}
{{if .Samples}}<h2>Samples of failed requests</h2>{{range .Samples}}<details><summary><b class="bad">{{if .Status}}{{.Status}}{{else}}no reply{{end}}</b> {{.Request}} <code>{{.Method}} {{.URL}}</code></summary>{{if .Error}}<p class="bad">{{.Error}}</p>{{end}}{{range .FailedChecks}}<p>✖ {{.Name}}</p>{{end}}{{if .Body}}<pre>{{.Body}}</pre>{{end}}</details>{{end}}{{end}}{{end}}</html>`))

// HTML is a report in one file, with charts, that can be sent to others.
func (r *Result) HTML() (string, error) {
	if r.Summary == nil {
		r.Summary = newMetrics("All requests").snapshot(1)
	}
	var b strings.Builder
	err := page.Execute(&b, struct {
		R      *Result
		Graphs []template.HTML
	}{r, r.graphs()})
	return b.String(), err
}
