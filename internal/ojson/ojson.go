// Package ojson reads and writes JSON without losing key order or number precision.
// Both matter here: message ids are often integers that do not fit a float64, and people
// expect an imported or exported document to keep the order it was written in.
//
// Values are nil, bool, string, json.Number, []any and *Object.
package ojson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
)

type Object struct {
	Keys []string
	m    map[string]any
}

func New() *Object { return &Object{m: map[string]any{}} }

// Of builds an object from alternating keys and values.
func Of(kv ...any) *Object {
	o := New()
	for i := 0; i+1 < len(kv); i += 2 {
		o.Set(kv[i].(string), kv[i+1])
	}
	return o
}

func (o *Object) Get(k string) (any, bool) {
	if o == nil {
		return nil, false
	}
	v, ok := o.m[k]
	return v, ok
}

// V returns the value or nil.
func (o *Object) V(k string) any { v, _ := o.Get(k); return v }

func (o *Object) Has(k string) bool { _, ok := o.Get(k); return ok }

func (o *Object) Set(k string, v any) *Object {
	if _, ok := o.m[k]; !ok {
		o.Keys = append(o.Keys, k)
	}
	o.m[k] = v
	return o
}

func (o *Object) Delete(k string) {
	if _, ok := o.m[k]; !ok {
		return
	}
	delete(o.m, k)
	for i, x := range o.Keys {
		if x == k {
			o.Keys = append(o.Keys[:i], o.Keys[i+1:]...)
			return
		}
	}
}

func (o *Object) Len() int {
	if o == nil {
		return 0
	}
	return len(o.Keys)
}

func (o *Object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	if err := write(&b, o, "", ""); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

const maxDepth = 2000

func (o *Object) UnmarshalJSON(b []byte) error {
	v, err := Parse(b)
	if err != nil {
		return err
	}
	x, isObject := v.(*Object)
	if !isObject {
		return errors.New("expected a JSON object")
	}
	*o = *x
	return nil
}

func Parse(data []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	v, err := value(d, 0)
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after the JSON value")
	}
	return v, nil
}

func value(d *json.Decoder, depth int) (any, error) {
	if depth > maxDepth {
		return nil, errors.New("JSON is nested too deeply")
	}
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return t, nil
	}
	if delim == '[' {
		arr := []any{}
		for d.More() {
			v, err := value(d, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		_, err = d.Token()
		return arr, err
	}
	o := New()
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return nil, err
		}
		v, err := value(d, depth+1)
		if err != nil {
			return nil, err
		}
		o.Set(k.(string), v)
	}
	_, err = d.Token()
	return o, err
}

// Compact is JSON.stringify(v).
func Compact(v any) string { return render(v, "") }

// Pretty is JSON.stringify(v, null, 2).
func Pretty(v any) string { return render(v, "  ") }

func render(v any, indent string) string {
	var b bytes.Buffer
	if err := write(&b, v, indent, ""); err != nil {
		return ""
	}
	return b.String()
}

func quote(b *bytes.Buffer, s string) {
	e := json.NewEncoder(b)
	e.SetEscapeHTML(false)
	_ = e.Encode(s)
	b.Truncate(b.Len() - 1) // Encode adds a newline
}

func write(b *bytes.Buffer, v any, indent, cur string) error {
	next, nl, colon := "", "", ":"
	if indent != "" {
		next, nl, colon = cur+indent, "\n", ": "
	}
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case string:
		quote(b, x)
	case json.Number:
		b.WriteString(x.String())
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case *Object:
		if x == nil {
			b.WriteString("null")
			return nil
		}
		if len(x.Keys) == 0 {
			b.WriteString("{}")
			return nil
		}
		b.WriteByte('{')
		for i, k := range x.Keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(nl + next)
			quote(b, k)
			b.WriteString(colon)
			if err := write(b, x.m[k], indent, next); err != nil {
				return err
			}
		}
		b.WriteString(nl + cur + "}")
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return nil
		}
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(nl + next)
			if err := write(b, e, indent, next); err != nil {
				return err
			}
		}
		b.WriteString(nl + cur + "]")
	default:
		// structs, maps and slices of other types: go through encoding/json once
		raw, err := json.Marshal(x)
		if err != nil {
			return err
		}
		p, err := Parse(raw)
		if err != nil {
			return err
		}
		return write(b, p, indent, cur)
	}
	return nil
}

// From converts any Go value to ojson values.
func From(v any) any {
	switch v.(type) {
	case nil, bool, string, json.Number, *Object:
		return v
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	out, _ := Parse(raw)
	return out
}

// String is JavaScript's String(v), except that objects become JSON and integers keep every digit.
func String(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case json.Number:
		return Num(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return Float(x)
	}
	return Compact(v)
}

func Num(n json.Number) string {
	s := n.String()
	if !strings.ContainsAny(s, ".eE") {
		return s
	}
	f, err := n.Float64()
	if err != nil {
		return s
	}
	return Float(f)
}

func Float(f float64) string {
	if a := math.Abs(f); a != 0 && (a >= 1e21 || a < 1e-6) {
		return strconv.FormatFloat(f, 'e', -1, 64)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// Equal compares two values; objects compare without regard to key order and 1 equals 1.0.
func Equal(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		return ok && Num(x) == Num(y)
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !Equal(x[i], y[i]) {
				return false
			}
		}
		return true
	case *Object:
		y, ok := b.(*Object)
		if !ok || x.Len() != y.Len() {
			return false
		}
		for _, k := range x.Keys {
			v, ok := y.Get(k)
			if !ok || !Equal(x.m[k], v) {
				return false
			}
		}
		return true
	case nil, bool, string:
		return a == b
	}
	return false
}

// Canonical is Compact with sorted keys, for sorting and hashing.
func Canonical(v any) string {
	switch x := v.(type) {
	case *Object:
		keys := append([]string(nil), x.Keys...)
		sort.Strings(keys)
		var sb strings.Builder
		sb.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(strconv.Quote(k) + ":" + Canonical(x.m[k]))
		}
		return sb.String() + "}"
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = Canonical(e)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case json.Number:
		return Num(x)
	}
	return Compact(v)
}

// Path is one parsed step list, for example $.a.b[0]['c-d'].
type Path []any // string or int

func ParsePath(p string) Path {
	p = strings.TrimSpace(p)
	if strings.HasPrefix(p, "$") {
		p = strings.TrimPrefix(p[1:], ".")
	}
	var out Path
	for i := 0; i < len(p); {
		switch p[i] {
		case '.':
			i++
		case ']':
			i++
		case '[':
			if i+1 < len(p) && (p[i+1] == '\'' || p[i+1] == '"') {
				end := strings.Index(p[i+2:], string(p[i+1])+"]")
				if end < 0 {
					return append(out, p[i+2:])
				}
				out = append(out, p[i+2:i+2+end])
				i += end + 4
				continue
			}
			end := strings.IndexByte(p[i:], ']')
			if end < 0 {
				end = len(p) - i
			}
			tok := p[i+1 : i+end]
			if n, err := strconv.Atoi(tok); err == nil {
				out = append(out, n)
			} else {
				out = append(out, tok)
			}
			i += end + 1
		default:
			end := strings.IndexAny(p[i:], ".[]")
			if end < 0 {
				end = len(p) - i
			}
			out = append(out, p[i:i+end])
			i += end
		}
	}
	return out
}

func (p Path) String() string {
	var sb strings.Builder
	sb.WriteByte('$')
	for _, s := range p {
		switch x := s.(type) {
		case int:
			fmt.Fprintf(&sb, "[%d]", x)
		case string:
			if x == "" || strings.ContainsAny(x, ".[]' \"") {
				sb.WriteString("['" + x + "']")
			} else {
				sb.WriteString("." + x)
			}
		}
	}
	return sb.String()
}

// Lookup finds a value by path. Array indexes may be negative, and `length` works on arrays.
func (p Path) Lookup(v any) (any, bool) {
	for _, s := range p {
		switch x := v.(type) {
		case *Object:
			k, ok := s.(string)
			if !ok {
				k = strconv.Itoa(s.(int))
			}
			if v, ok = x.Get(k); !ok {
				return nil, false
			}
		case []any:
			i, ok := s.(int)
			if !ok {
				if s == "length" {
					v = json.Number(strconv.Itoa(len(x)))
					continue
				}
				n, err := strconv.Atoi(s.(string))
				if err != nil {
					return nil, false
				}
				i = n
			}
			if i < 0 {
				i += len(x)
			}
			if i < 0 || i >= len(x) {
				return nil, false
			}
			v = x[i]
		default:
			return nil, false
		}
	}
	return v, true
}

func Lookup(v any, path string) (any, bool) { return ParsePath(path).Lookup(v) }
