package cli

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

// UsageError is a mistake in the command, not a failed test.
type UsageError struct{ msg string }

func (e *UsageError) Error() string { return e.msg }

func bad(format string, a ...any) error { return &UsageError{fmt.Sprintf(format, a...)} }

const (
	flagOption  = iota + 1 // without a value
	valueOption            // the last one counts
	listOption             // may be repeated
)

var options = map[string]int{
	"quiet": flagOption, "insecure": flagOption, "include": flagOption, "verbose": flagOption, "yes": flagOption, "save": flagOption, "help": flagOption, "no-keepalive": flagOption, "no-redirects": flagOption,
	"track-callbacks": flagOption, "fail-on-error": flagOption, "data-random": flagOption, "stop-on-fail": flagOption, "resolve": flagOption,
	"header": listOption, "var": listOption, "threshold": listOption, "request": listOption, "stage": listOption, "stages": listOption, "target": listOption, "host": listOption, "ignore": listOption,
}

var short = map[string]string{"X": "method", "H": "header", "d": "data", "o": "out", "q": "quiet", "k": "insecure", "i": "include", "h": "help", "e": "env", "y": "yes"}

func init() {
	for _, n := range strings.Fields(`method data out env server token data-dir instance curl url collection preset suite name baseline noise
		tps duration ramp vus iterations rate-limit max-in-flight max-iterations saturation think jitter timeout data-file abort-error-rate callback-timeout cb-port cb-host cb-base delay
		report json csv junit to`) {
		options[n] = valueOption
	}
}

type args struct {
	pos []string
	m   map[string][]string
}

func (a *args) has(n string) bool { return len(a.m[n]) > 0 }
func (a *args) get(n string) string {
	if l := a.m[n]; len(l) > 0 {
		return l[len(l)-1]
	}
	return ""
}

func parseArgs(argv []string) (*args, error) {
	a := &args{m: map[string][]string{}}
	for i := 0; i < len(argv); i++ {
		s := argv[i]
		if s == "--" {
			a.pos = append(a.pos, argv[i+1:]...)
			break
		}
		if s == "-" || !strings.HasPrefix(s, "-") {
			a.pos = append(a.pos, s)
			continue
		}
		name, val, given := strings.Cut(strings.TrimPrefix(s, "--"), "=")
		if !strings.HasPrefix(s, "--") {
			name, val, given = s[1:2], strings.TrimPrefix(s[2:], "="), len(s) > 2
			if name = short[name]; name == "" {
				return nil, bad("Unknown option %s", s)
			}
		}
		switch options[name] {
		case 0:
			return nil, bad("Unknown option --%s", name)
		case flagOption:
			if !given {
				val = "true"
			}
			on, err := strconv.ParseBool(val)
			if err != nil {
				return nil, bad("--%s takes no value", name)
			}
			if delete(a.m, name); on {
				a.m[name] = []string{"true"}
			}
			continue
		}
		if !given {
			if i++; i >= len(argv) {
				return nil, bad("Missing value for --%s", name)
			}
			val = argv[i]
		}
		a.m[name] = append(a.m[name], val)
	}
	return a, nil
}

// seconds reads "30", "30s", "500ms", "2m" and "1h30m".
func seconds(name, v string) (float64, error) {
	if n, err := strconv.ParseFloat(v, 64); err == nil && n >= 0 {
		return n, nil
	}
	d, err := time.ParseDuration(strings.ToLower(v))
	if err != nil || d < 0 {
		return 0, bad("Invalid duration %q for --%s (use for example 30s, 5m or 1h)", v, name)
	}
	return d.Seconds(), nil
}

var threshold = regexp.MustCompile(`^\s*([A-Za-z][\w]*)\s*(<=|>=|<|>)\s*([\d.]+)\s*(?:%|ms)?\s*$`)
var metrics = []string{"p50", "p75", "p90", "p95", "p99", "avg", "max", "min", "errorRate", "checkRate", "rps", "dropped", "cbP95", "cbTimeouts", "cbTimeoutRate"}

func (a *args) config(c model.RunConfig) (model.RunConfig, error) {
	var first error
	number := func(name string, set func(float64)) {
		if !a.has(name) {
			return
		}
		n, err := strconv.ParseFloat(a.get(name), 64)
		if err != nil || n < 0 {
			if first == nil {
				first = bad("--%s needs a number, not %q", name, a.get(name))
			}
			return
		}
		set(n)
	}
	dur := func(name string, set func(sec float64)) {
		if !a.has(name) {
			return
		}
		n, err := seconds(name, a.get(name))
		if err != nil && first == nil {
			first = err
		}
		set(n)
	}
	if a.has("vus") || a.has("iterations") {
		c.Mode = "vus"
	}
	if a.has("tps") || a.has("stages") || a.has("stage") {
		c.Mode = "rate"
	}
	number("tps", func(n float64) { c.TPS = n; c.UseStages = false })
	dur("duration", func(n float64) { c.DurationSec = n })
	dur("ramp", func(n float64) { c.RampUpSec = n })
	number("vus", func(n float64) { c.VUs = int(n) })
	number("iterations", func(n float64) {
		if c.Iterations = int64(n); !a.has("duration") {
			c.DurationSec = 0
		}
	})
	number("rate-limit", func(n float64) { c.RateLimit = n })
	number("max-in-flight", func(n float64) { c.MaxInFlight = int(n) })
	number("max-iterations", func(n float64) { c.MaxIterations = int64(n) })
	number("abort-error-rate", func(n float64) { c.AbortOnErrorRatePct = n })
	dur("think", func(n float64) { c.ThinkTimeMs = int(n * 1000) })
	dur("jitter", func(n float64) { c.ThinkJitterMs = int(n * 1000) })
	dur("timeout", func(n float64) { c.TimeoutMs = int(n * 1000) })
	dur("callback-timeout", func(n float64) { c.CallbackTimeoutMs = int(n * 1000) })
	if first != nil {
		return c, first
	}
	if a.has("saturation") {
		if c.Saturation = a.get("saturation"); c.Saturation != "drop" && c.Saturation != "queue" {
			return c, bad("--saturation must be drop or queue")
		}
	}
	if a.has("name") {
		c.Name = a.get("name")
	}
	if a.has("no-keepalive") {
		c.KeepAlive = model.Bool(false)
	}
	if a.has("no-redirects") {
		c.FollowRedirects = model.Bool(false)
	}
	c.Insecure = c.Insecure || a.has("insecure")
	c.TrackCallbacks = c.TrackCallbacks || a.has("track-callbacks")
	if list := slices.Concat(a.m["stages"], a.m["stage"]); len(list) > 0 {
		c.UseStages, c.Stages = true, nil
		for _, s := range strings.Split(strings.Join(list, ","), ",") {
			d, tps, found := strings.Cut(strings.TrimSpace(s), ":")
			n, err := strconv.ParseFloat(tps, 64)
			if !found || err != nil || n < 0 {
				return c, bad("The stage %q must look like 30s:100 (duration:requests per second)", s)
			}
			sec, err := seconds("stages", d)
			if err != nil {
				return c, err
			}
			c.Stages = append(c.Stages, model.Stage{DurationSec: sec, TPS: n})
		}
	}
	if a.has("fail-on-error") {
		c.Thresholds = append(c.Thresholds, model.Threshold{Metric: "errorRate", Op: "<=", Value: 0})
	}
	for _, t := range a.m["threshold"] {
		m := threshold.FindStringSubmatch(t)
		if m == nil {
			return c, bad("Invalid threshold %q (for example \"p95<500\" or \"errorRate<1\")", t)
		}
		i := slices.IndexFunc(metrics, func(x string) bool { return strings.EqualFold(x, strings.ReplaceAll(m[1], "_", "")) })
		v, err := strconv.ParseFloat(m[3], 64)
		if i < 0 || err != nil {
			return c, bad("Unknown threshold %q. Possible: %s", t, strings.Join(metrics, " "))
		}
		c.Thresholds = append(c.Thresholds, model.Threshold{Metric: metrics[i], Op: m[2], Value: v})
	}
	if a.has("data-file") {
		rows, err := readRows(a.get("data-file"))
		if err != nil {
			return c, err
		}
		c.Data = model.RunData{Mode: "sequential", Rows: []map[string]any{}}
		if a.has("data-random") {
			c.Data.Mode = "random"
		}
		raw, _ := json.Marshal(rows)
		if err := json.Unmarshal(raw, &c.Data.Rows); err != nil {
			return c, err
		}
	}
	return c, nil
}

// readRows reads CSV (comma, semicolon or tab) or a JSON list of objects. The columns keep their order.
func readRows(file string) ([]*ojson.Object, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, bad("%v", err)
	}
	b = bytes.TrimPrefix(b, []byte("\ufeff"))
	var rows []*ojson.Object
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '[' {
		if err := json.Unmarshal(t, &rows); err != nil || slices.Contains(rows, nil) {
			return nil, bad("%s must contain a JSON list of objects", file)
		}
	} else {
		r := csv.NewReader(bytes.NewReader(b))
		head, _, _ := bytes.Cut(b, []byte("\n"))
		for _, c := range ";\t" {
			if bytes.Count(head, []byte(string(c))) > bytes.Count(head, []byte(string(r.Comma))) {
				r.Comma = c
			}
		}
		r.LazyQuotes, r.FieldsPerRecord = true, -1
		all, err := r.ReadAll()
		if err != nil {
			return nil, bad("%s: %v", file, err)
		}
		for i, rec := range all {
			if i == 0 || len(rec) == 1 && rec[0] == "" {
				continue
			}
			o := ojson.New()
			for k, name := range all[0] {
				if name = strings.TrimSpace(name); name != "" {
					v := ""
					if k < len(rec) {
						v = rec[k]
					}
					o.Set(name, v)
				}
			}
			rows = append(rows, o)
		}
	}
	if len(rows) == 0 {
		return nil, bad("%s contains no data rows", file)
	}
	return rows, nil
}
