package convert

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-yaml"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

const supported = "cURL command(s), Postman collection/environment v2.x, OpenAPI 3.x / Swagger 2.0 (JSON or YAML), HAR, ApiStorm export (JSON or YAML)"

const MaxImport = 50 << 20

// ParseStructured reads JSON or YAML.
func ParseStructured(text string) (any, string, error) {
	t := strings.TrimSpace(strings.TrimPrefix(text, "\ufeff"))
	v, jerr := ojson.Parse([]byte(t))
	if jerr == nil {
		return v, "JSON", nil
	}
	if strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		return nil, "", model.Errf(400, "This looks like JSON but cannot be read: %v", jerr)
	}
	v, err := ParseYAML([]byte(t))
	if err != nil {
		return nil, "", err
	}
	if o := asObj(v); o == nil {
		return nil, "", model.Errf(400, "Unrecognised format. Supported: %s.", supported)
	}
	return v, "YAML", nil
}

func ParseYAML(b []byte) (any, error) {
	var y any
	if err := yaml.UnmarshalWithOptions(b, &y, yaml.UseOrderedMap()); err != nil {
		msg, _, _ := strings.Cut(yaml.FormatError(err, false, false), "\n")
		return nil, model.Errf(400, "YAML: %s", msg)
	}
	left := 5_000_000 // anchors can multiply a small file into a huge one
	v := fromYAML(y, &left)
	if left < 0 {
		return nil, model.Errf(400, "The YAML document is too large")
	}
	return v, nil
}

func fromYAML(v any, left *int) any {
	if *left--; *left < 0 {
		return nil
	}
	switch x := v.(type) {
	case yaml.MapSlice:
		o := ojson.New()
		for _, it := range x {
			o.Set(fmt.Sprint(it.Key), fromYAML(it.Value, left))
		}
		return o
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = fromYAML(e, left)
		}
		return out
	case nil, bool, string:
		return v
	case int, int64, uint64:
		return json.Number(fmt.Sprint(x))
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Sprint(x)
		}
		return json.Number(ojson.Float(x))
	case time.Time:
		return x.Format(time.RFC3339Nano)
	}
	return fmt.Sprint(v)
}

// ToYAML writes any value as YAML and keeps the key order.
func ToYAML(v any) (string, error) {
	out, err := yaml.MarshalWithOptions(toYAML(ojson.From(v)), yaml.Indent(2), yaml.IndentSequence(true), yaml.UseLiteralStyleIfMultiline(true))
	return string(out), err
}

func toYAML(v any) any {
	switch x := v.(type) {
	case obj:
		m := make(yaml.MapSlice, len(x.Keys))
		for i, k := range x.Keys {
			m[i] = yaml.MapItem{Key: k, Value: toYAML(x.V(k))}
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = toYAML(e)
		}
		return out
	case json.Number:
		if n, err := strconv.ParseInt(x.String(), 10, 64); err == nil {
			return n
		}
		if n, err := strconv.ParseUint(x.String(), 10, 64); err == nil {
			return n
		}
		f, _ := x.Float64()
		return f
	}
	return v
}

// Imported is the result of reading a file. Kind says which field is set.
type Imported struct {
	Kind        string // request collection environment workspace
	Request     *model.Request
	Collection  *model.Collection
	Environment *model.Environment
	Workspace   *Workspace
	Errors      []string
	Source      string
}

// Workspace is a full backup. Parts that this package does not look into stay raw.
type Workspace struct {
	Format       string               `json:"format"`
	Version      int                  `json:"version"`
	ExportedAt   string               `json:"exportedAt"`
	Collections  []*model.Collection  `json:"collections"`
	Environments []*model.Environment `json:"environments"`
	Globals      []model.KV           `json:"globals"`
	Presets      []json.RawMessage    `json:"presets,omitempty"`
	Bins         []json.RawMessage    `json:"bins,omitempty"`
	Listeners    []json.RawMessage    `json:"listeners,omitempty"`
	Mocks        []json.RawMessage    `json:"mocks,omitempty"`
	Schedules    []json.RawMessage    `json:"schedules,omitempty"`
	Targets      []json.RawMessage    `json:"targets,omitempty"`
	Suites       []json.RawMessage    `json:"suites,omitempty"`
	Golden       []json.RawMessage    `json:"golden,omitempty"`
	Specs        []APISpec            `json:"specs,omitempty"`
	SMPP         []json.RawMessage    `json:"smpp,omitempty"`
	Centres      []json.RawMessage    `json:"smsc,omitempty"`
	Messages     []json.RawMessage    `json:"smsTemplates,omitempty"`
	Generators   []json.RawMessage    `json:"generatorPresets,omitempty"`
}

// APISpec is the API description of one collection.
type APISpec struct {
	CollectionID string          `json:"collectionId"`
	Spec         json.RawMessage `json:"spec"`
}

func into(v any, to any) error {
	if err := json.Unmarshal([]byte(ojson.Compact(v)), to); err != nil {
		return model.Errf(400, "The file is damaged: %v", err)
	}
	return nil
}

// Detect finds out what a text is and converts it.
func Detect(text, filename string) (*Imported, error) {
	t := strings.TrimSpace(strings.TrimPrefix(text, "\ufeff"))
	if t == "" {
		return nil, model.Errf(400, "Nothing to import")
	}
	if cmds := SplitCurls(t); len(cmds) > 0 && t[0] != '{' && t[0] != '[' {
		out := &Imported{Source: "curl"}
		var reqs []*model.Request
		for _, c := range cmds {
			if r, err := ParseCurl(c); err != nil {
				out.Errors = append(out.Errors, err.Error())
			} else {
				reqs = append(reqs, r)
			}
		}
		switch len(reqs) {
		case 0:
			return nil, model.Errf(400, "%s", out.Errors[0])
		case 1:
			out.Kind, out.Request = "request", reqs[0]
		default:
			out.Kind = "collection"
			out.Collection = (&model.Collection{Name: "Imported cURLs " + time.Now().Format("2006-01-02 15:04"), Requests: reqs}).Normalize()
		}
		return out, nil
	}
	v, format, err := ParseStructured(t)
	if err != nil {
		return nil, err
	}
	o := asObj(v)
	in := ""
	if filename != "" {
		in = " in " + filename
	}
	if o == nil {
		return nil, model.Errf(400, "Unrecognised content%s. Supported: %s.", in, supported)
	}
	out := &Imported{Source: "apistorm"}
	switch f := asStr(o.V("format")); {
	case f == "apistorm-workspace":
		out.Kind, out.Workspace = "workspace", &Workspace{}
		err = into(o, out.Workspace)
	case f == "apistorm-collection":
		out.Kind, out.Collection = "collection", &model.Collection{}
		if err = into(o.V("collection"), out.Collection); err == nil {
			out.Collection.Normalize()
		}
	case f == "apistorm-environment":
		out.Kind, out.Environment = "environment", &model.Environment{}
		err = into(o.V("environment"), out.Environment)
	case isPostmanCollection(o):
		out.Kind, out.Collection, out.Source = "collection", fromPostman(o), "Postman"
	case IsOpenAPI(o):
		s := NewSpec(o)
		out.Kind, out.Collection, out.Source = "collection", s.ToCollection(), "OpenAPI "+asStr(o.V("openapi"))+" ("+format+")"
		if s.V2 {
			out.Source = "Swagger " + asStr(o.V("swagger")) + " (" + format + ")"
		}
	case asObj(o.V("log")) != nil && field(o, "log", "entries") != nil:
		out.Kind, out.Collection, out.Source = "collection", fromHAR(o), "HAR"
	case isPostmanEnvironment(o):
		out.Kind, out.Environment, out.Source = "environment", envFromPostman(o), "Postman"
	case o.Has("method") && o.Has("url"):
		out.Kind, out.Request = "request", &model.Request{}
		if err = into(o, out.Request); err == nil {
			out.Request.ID, out.Request.Rev = "", 0
			out.Request.Normalize()
		}
	default:
		return nil, model.Errf(400, "Unrecognised %s%s. Supported: %s.", format, in, supported)
	}
	return out, err
}

// Fetch downloads a specification or collection.
func Fetch(raw string) (text, filename string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "", "", model.Errf(400, "Invalid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", model.Errf(400, "Only http(s) URLs can be imported")
	}
	req, _ := http.NewRequest("GET", u.String(), nil)
	req.Header.Set("Accept", "application/json, application/yaml, text/yaml, */*")
	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", "", model.Errf(400, "Download failed: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		return "", "", model.Errf(400, "Download failed: HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, MaxImport+1))
	if err != nil {
		return "", "", model.Errf(400, "Download failed: %v", err)
	}
	if len(b) > MaxImport {
		return "", "", model.Errf(413, "File is larger than 50 MB")
	}
	return string(b), path.Base(u.Path), nil
}

/* ------------------------------------------------------------------- HAR */

func fromHAR(o obj) *model.Collection {
	c := &model.Collection{Name: "HAR import"}
	skip := map[string]bool{"content-length": true, "host": true, "connection": true, "accept-encoding": true}
	for _, e := range asList(field(o, "log", "entries")) {
		src := asObj(field(e, "request"))
		u, err := url.Parse(asStr(src.V("url")))
		if err != nil || u.Host == "" {
			continue
		}
		r := model.NewRequest()
		r.Method, r.URL, r.Folder, r.Auth = asStr(src.V("method")), u.Scheme+"://"+u.Host+u.EscapedPath(), u.Host, model.Auth{"type": "none"}
		r.Name = short(r.Method+" "+u.Path, 80)
		pairs := func(v any) (out []model.KV) {
			for _, x := range asList(v) {
				out = append(out, model.Pair(asStr(field(x, "name")), unescape(asStr(field(x, "value")))))
			}
			return out
		}
		if r.Params = pairs(src.V("queryString")); r.Params == nil {
			r.Params = splitPairs(u.RawQuery)
		}
		pd := asObj(src.V("postData"))
		mt, body := strings.ToLower(asStr(pd.V("mimeType"))), asStr(pd.V("text"))
		switch {
		case strings.Contains(mt, "json"):
			r.Body.Mode, r.Body.Raw = "json", body
			if v, err := ojson.Parse([]byte(body)); err == nil {
				r.Body.Raw = ojson.Pretty(v)
			}
		case strings.Contains(mt, "x-www-form-urlencoded"):
			r.Body.Mode = "urlencoded"
			if r.Body.Form = pairs(pd.V("params")); r.Body.Form == nil {
				r.Body.Form = splitPairs(body)
			}
		case strings.Contains(mt, "multipart"):
			r.Body.Mode = "formdata"
			for _, x := range asList(pd.V("params")) {
				f := model.Pair(asStr(field(x, "name")), asStr(field(x, "value")))
				if f.Type = "text"; asStr(field(x, "fileName")) != "" {
					f.Type, f.FileName = "file", asStr(field(x, "fileName"))
				}
				r.Body.Form = append(r.Body.Form, f)
			}
		case strings.Contains(mt, "xml"):
			r.Body.Mode, r.Body.Raw = "xml", body
		case body != "":
			r.Body.Mode, r.Body.Raw = "text", body
		}
		for _, h := range asList(src.V("headers")) {
			k := asStr(field(h, "name"))
			lk := strings.ToLower(k)
			if strings.HasPrefix(k, ":") || skip[lk] || lk == "content-type" && r.Body.Mode == "formdata" {
				continue
			}
			r.Headers = append(r.Headers, model.Pair(k, asStr(field(h, "value"))))
		}
		c.Requests = append(c.Requests, r)
	}
	c.Description = "Imported " + strconv.Itoa(len(c.Requests)) + " requests from HAR"
	return c.Normalize()
}
