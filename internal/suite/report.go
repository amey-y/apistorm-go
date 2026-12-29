package suite

import (
	"encoding/xml"
	"fmt"
	"html/template"
	"strings"
	"time"

	"apistorm/internal/ojson"
)

// Reasons lists why a cell failed, in plain words.
func (c *Cell) Reasons() []string {
	var out []string
	if c.Error != "" {
		out = append(out, c.Error)
	}
	for _, k := range c.Checks {
		if !k.Pass && !k.Skipped {
			s := "Check failed: " + k.Name
			if k.Error != "" {
				s += " (" + k.Error + ")"
			} else if k.Actual != nil {
				s += fmt.Sprintf(" (actual: %v)", k.Actual)
			}
			out = append(out, s)
		}
	}
	for _, v := range c.Contract {
		out = append(out, "Does not match the API description: "+v)
	}
	out = append(out, c.Delivery.texts()...)
	if c.Diff != nil {
		for _, d := range c.Diff.Differences {
			if d.Allowed != "" {
				continue
			}
			switch d.Kind {
			case "missing":
				out = append(out, d.Path+" is missing, expected "+value(d.Want))
			case "added":
				out = append(out, d.Path+" was not expected: "+value(d.Got))
			default:
				out = append(out, d.Path+": expected "+value(d.Want)+", got "+value(d.Got))
			}
		}
	}
	if len(out) == 0 && c.Verdict == Fail {
		out = append(out, fmt.Sprintf("Status %d", c.Status))
	}
	return out
}

func value(v any) string {
	s := ojson.Compact(ojson.From(v))
	if r := []rune(s); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}

func (s *Step) Label() string {
	n := s.Name
	if s.Row > 0 {
		n += fmt.Sprintf(" [row %d]", s.Row)
	}
	if s.Phase != "test" {
		n += " (" + s.Phase + ")"
	}
	return n
}

/* ------------------------------------------------------------------ JUnit */

type junitSuites struct {
	XMLName  xml.Name     `xml:"testsuites"`
	Name     string       `xml:"name,attr"`
	Tests    int          `xml:"tests,attr"`
	Failures int          `xml:"failures,attr"`
	Time     string       `xml:"time,attr"`
	Suites   []junitSuite `xml:"testsuite"`
}

type junitSuite struct {
	Name      string      `xml:"name,attr"`
	Tests     int         `xml:"tests,attr"`
	Failures  int         `xml:"failures,attr"`
	Skipped   int         `xml:"skipped,attr"`
	Time      string      `xml:"time,attr"`
	Timestamp string      `xml:"timestamp,attr"`
	Cases     []junitCase `xml:"testcase"`
}

type junitCase struct {
	Name    string        `xml:"name,attr"`
	Class   string        `xml:"classname,attr"`
	Time    string        `xml:"time,attr"`
	Failure *junitMessage `xml:"failure"`
	Skipped *struct{}     `xml:"skipped"`
}

type junitMessage struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

// JUnit is the format CI servers read. Every target is a test suite.
func (r *Result) JUnit() ([]byte, error) {
	sec := func(ms float64) string { return fmt.Sprintf("%.3f", ms/1000) }
	out := junitSuites{Name: r.Name, Time: sec(float64(r.DurationMs))}
	for i, t := range r.Targets {
		s := junitSuite{Name: t.Name, Timestamp: r.StartedAt.UTC().Format("2006-01-02T15:04:05")}
		total := 0.0
		for _, st := range r.Steps {
			c := st.Cells[i]
			k := junitCase{Name: st.Label(), Class: strings.Trim(r.Name+"."+strings.ReplaceAll(st.Folder, " / ", "."), "."), Time: sec(c.TimeMs)}
			switch c.Verdict {
			case Fail:
				why := c.Reasons()
				k.Failure = &junitMessage{why[0], strings.Join(why, "\n")}
				s.Failures++
			case Skipped:
				k.Skipped = &struct{}{}
				s.Skipped++
			}
			total += c.TimeMs
			s.Cases = append(s.Cases, k)
		}
		s.Tests, s.Time = len(s.Cases), sec(total)
		out.Tests, out.Failures = out.Tests+s.Tests, out.Failures+s.Failures
		out.Suites = append(out.Suites, s)
	}
	b, err := xml.MarshalIndent(out, "", "  ")
	return append([]byte(xml.Header), b...), err
}

/* ------------------------------------------------------------------- HTML */

var page = template.Must(template.New("report").Funcs(template.FuncMap{
	"time":  func(t time.Time) string { return t.Format("2006-01-02 15:04:05 MST") },
	"ms":    func(f float64) string { return fmt.Sprintf("%.0f ms", f) },
	"sec":   func(ms int64) string { return fmt.Sprintf("%.1f s", float64(ms)/1000) },
	"value": func(v any) string { return value(v) },
	"inc":   func(i int) int { return i + 1 },
}).Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>{{.Name}}: {{.Status}}</title><style>
:root{color-scheme:light dark;--ok:#0a7d0a;--bad:#c02f2f;--line:#8884;--soft:#8881}@media(prefers-color-scheme:dark){:root{--ok:#4cc54c;--bad:#f07272}}
body{font:14px/1.5 system-ui,sans-serif;max-width:1200px;margin:24px auto;padding:0 16px}h1{font-size:22px;margin:0}table{border-collapse:collapse;width:100%;margin:14px 0}th,td{border-bottom:1px solid var(--line);padding:6px 8px;text-align:left;vertical-align:top}
.pass{color:var(--ok)}.fail{color:var(--bad)}.muted,.skipped{opacity:.65}code,pre{font:12px/1.45 ui-monospace,monospace}pre{background:var(--soft);padding:10px;border-radius:6px;white-space:pre-wrap;word-break:break-word;max-height:420px;overflow:auto}
details{border:1px solid var(--line);border-radius:8px;margin:8px 0;padding:8px 12px}summary{cursor:pointer}.pill{font-weight:600;text-transform:uppercase}.scroll{overflow-x:auto}</style>
<h1>{{.Name}} <span class="pill {{if eq .Status "passed"}}pass{{else}}fail{{end}}">{{.Status}}</span></h1>
<p class="muted">{{time .StartedAt}}, {{sec .DurationMs}}{{if .By}}, started by {{.By}}{{end}}{{if .Golden}}, compared with saved replies{{end}}</p>
{{$r := .}}<div class="scroll"><table><tr><th>Target<th>Passed<th>Failed<th>Skipped<th>Average time</tr>{{range $i, $t := .Targets}}<tr><td>{{$t.Name}}{{if and (eq $i $r.Baseline) (not $r.Golden)}} <span class="muted">(baseline)</span>{{end}}{{if $t.Production}} <b>production</b>{{end}}<td class="pass">{{$t.Passed}}<td {{if $t.Failed}}class="fail"{{end}}>{{$t.Failed}}<td>{{$t.Skipped}}<td>{{ms $t.AvgMs}}</tr>{{end}}</table>
<table><tr><th>Request{{range .Targets}}<th>{{.Name}}{{end}}</tr>{{range .Steps}}<tr><td><a href="#s{{.N}}">{{.Label}}</a>{{range .Cells}}<td class="{{.Verdict}}">{{if eq .Verdict "pass"}}✔{{else if eq .Verdict "fail"}}✖{{else}}–{{end}} {{if .Status}}{{.Status}}, {{ms .TimeMs}}{{end}}{{end}}</tr>{{end}}</table></div>
{{range .Steps}}{{$s := .}}<details id="s{{.N}}"{{range .Cells}}{{if eq .Verdict "fail"}} open{{break}}{{end}}{{end}}><summary><b>{{.Label}}</b> <code>{{.Method}} {{.URL}}</code></summary>
{{if .Noise}}<p class="muted">Changes by itself, so only the type was compared or it was ignored: {{range .Noise.TypeOnly}}<code>{{.}}</code> {{end}}{{range .Noise.Ignore}}<code>{{.}}</code> {{end}}</p>{{end}}
{{range $i, $c := .Cells}}<h3 class="{{.Verdict}}">{{(index $r.Targets $i).Name}}: {{.Verdict}}{{if .Status}} <small>({{.Status}} {{.StatusText}}, {{ms .TimeMs}})</small>{{end}}</h3>
{{with .Reasons}}<ul>{{range .}}<li>{{.}}{{end}}</ul>{{end}}
{{with .Delivery}}<p>{{with .Arrival}}At the message centre after {{ms .TookMs}}: {{.Parts}} × {{.Encoding}}{{if .State}}, {{.State}}{{end}}. {{end}}{{with .Report}}Delivery report after {{ms .TookMs}}: <b>{{.Status}}</b>.{{end}}</p>{{end}}
{{if .Sent}}<details><summary>Request and response</summary><pre>{{.Sent.Method}} {{.Sent.URL}}{{if .Sent.Body}}

{{.Sent.Body}}{{end}}</pre><pre>{{.Body}}</pre></details>{{end}}{{end}}</details>{{end}}</html>`))

// HTML is a report in one file that can be sent to others. Request headers are left out, because they contain credentials.
func (r *Result) HTML() (string, error) {
	var b strings.Builder
	err := page.Execute(&b, r)
	return b.String(), err
}
