// Package gen turns a Spec into rows. Every row is computed directly from its index, so
// memory use does not grow with the count and any row can be produced in any order.
package gen

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxText       = 5000      // longest message or fixed text, in characters
	MaxExclusions = 1_000_000 // numbers in the exclusion list
	maxDigits     = 15        // E.164 limit, country code included
)

type Country struct {
	Code     string   `json:"code"`
	Prefixes []string `json:"prefixes,omitempty"`
	Length   int      `json:"length,omitempty"`
	Weight   float64  `json:"weight,omitempty"`
}

type Template struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// Column describes one extra column. Which fields matter depends on Type.
type Column struct {
	Header string   `json:"header"`
	Type   string   `json:"type"`
	Value  string   `json:"value,omitempty"`  // text: the text; url: base URL; date: format
	Values []string `json:"values,omitempty"` // list
	Min    *float64 `json:"min,omitempty"`    // number, amount, date (days from today)
	Max    *float64 `json:"max,omitempty"`
	Length int      `json:"length,omitempty"` // otp: digits; seq: zero-padded width
	Lang   string   `json:"lang,omitempty"`   // names: a language code, or any
}

// Bad holds the percentage of rows given each kind of problem.
type Bad struct {
	Invalid   float64 `json:"invalid,omitempty"`
	Duplicate float64 `json:"duplicate,omitempty"`
	Blank     float64 `json:"blank,omitempty"`
	Content   float64 `json:"content,omitempty"`
}

type Spec struct {
	Count       int64     `json:"count"`
	Countries   []Country `json:"countries,omitempty"`
	Prefixes    []string  `json:"prefixes,omitempty"`
	Length      int       `json:"length,omitempty"` // includes the prefix, not the country code
	LeadingZero bool      `json:"leading_zero,omitempty"`
	Mode        string    `json:"mode,omitempty"` // random | sequential
	Start       int64     `json:"start,omitempty"`
	Style       string    `json:"style,omitempty"` // "" | + | 00
	Seed        int64     `json:"seed,omitempty"`  // 0 picks one
	Exclude     []string  `json:"exclude,omitempty"`

	Layout         string     `json:"layout,omitempty"` // numbers | message | variables
	PhoneHeader    string     `json:"phone_header,omitempty"`
	MessageHeader  string     `json:"message_header,omitempty"`
	TemplateHeader string     `json:"template_header,omitempty"`
	Templates      []Template `json:"templates,omitempty"`
	TemplateOrder  string     `json:"template_order,omitempty"` // rotate | random
	Columns        []Column   `json:"columns,omitempty"`
	Bad            Bad        `json:"bad,omitzero"`
	BaseDate       string     `json:"base_date,omitempty"`  // "today" for generated dates
	SMSLimits      bool       `json:"sms_limits,omitempty"` // pad messages to exact SMS lengths

	OptOut    List  `json:"opt_out,omitzero"`
	Blacklist List  `json:"blacklist,omitzero"`
	Summary   *bool `json:"summary,omitempty"` // expected results; on unless false

	Formats       []string `json:"formats,omitempty"` // csv | xlsx | xls
	IncludeHeader *bool    `json:"include_header,omitempty"`
	FileName      string   `json:"file_name,omitempty"`
	SaveDir       string   `json:"save_dir,omitempty"`
	RowsPerFile   int64    `json:"rows_per_file,omitempty"`
	Delimiter     string   `json:"delimiter,omitempty"`
	BOM           bool     `json:"bom,omitempty"`
	ExcelNumeric  bool     `json:"excel_numeric,omitempty"`
}

func (s *Spec) HasHeader() bool  { return s.IncludeHeader == nil || *s.IncludeHeader }
func (s *Spec) HasSummary() bool { return s.Summary == nil || *s.Summary }

var (
	digitsRe     = regexp.MustCompile(`^[0-9]+$`)
	columnTypes  = []string{"name", "first_name", "last_name", "number", "amount", "date", "otp", "url", "text", "list", "seq", "uuid"}
	knownFormats = []string{"csv", "xlsx", "xls"}
)

func oneOf(field, v string, allowed ...string) error {
	if slices.Contains(allowed, v) {
		return nil
	}
	return fmt.Errorf("%s must be one of %s, not %q", field, strings.Join(allowed, ", "), v)
}

func cleanPrefixes(in []string) ([]string, error) {
	var out []string
	for _, p := range in {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !digitsRe.MatchString(p) {
			return nil, fmt.Errorf("prefix %q must contain digits only", p)
		}
		out = append(out, p)
	}
	return out, nil
}

// Normalize fills in defaults and checks everything that does not depend on the number ranges.
// Defaults that would otherwise change between runs (seed, date) are written into the spec, so
// a stored spec always reproduces the same rows.
func (s *Spec) Normalize(maxCount int64) error {
	def := func(p *string, v string) {
		if strings.TrimSpace(*p) == "" {
			*p = v
		}
	}
	if s.Count < 1 {
		return fmt.Errorf("count must be at least 1")
	}
	if s.Count > maxCount {
		return fmt.Errorf("count is above this server's limit of %d", maxCount)
	}

	if s.Length == 0 {
		s.Length = 10
	}
	var err error
	if s.Prefixes, err = cleanPrefixes(s.Prefixes); err != nil {
		return err
	}
	if len(s.Countries) == 0 {
		s.Countries = []Country{{}}
	}
	if len(s.Countries) > 300 {
		return fmt.Errorf("at most 300 country codes are allowed")
	}
	total := len(s.Prefixes)
	for i := range s.Countries {
		c := &s.Countries[i]
		c.Code = strings.TrimPrefix(strings.TrimSpace(c.Code), "+")
		if c.Code != "" && (!digitsRe.MatchString(c.Code) || c.Code[0] == '0' || len(c.Code) > 5) {
			return fmt.Errorf("country code %q must be 1 to 5 digits and not start with 0", c.Code)
		}
		if c.Prefixes, err = cleanPrefixes(c.Prefixes); err != nil {
			return err
		}
		total += len(c.Prefixes)
		n := c.Length
		if n == 0 {
			n = s.Length
		}
		if n < 4 || n+len(c.Code) > maxDigits {
			return fmt.Errorf("length %d for country code %q is out of range: use at least 4 digits, and at most %d including the country code", n, c.Code, maxDigits)
		}
		if c.Weight < 0 || c.Weight > 1e6 || math.IsNaN(c.Weight) {
			return fmt.Errorf("weight for country code %q must be between 0 and 1000000", c.Code)
		}
	}
	if total > 5000 {
		return fmt.Errorf("at most 5000 prefixes are allowed")
	}

	def(&s.Mode, "random")
	if err := oneOf("mode", s.Mode, "random", "sequential"); err != nil {
		return err
	}
	if s.Start < 0 {
		return fmt.Errorf("start value cannot be negative")
	}
	if err := oneOf("number style", s.Style, "", "+", "00"); err != nil {
		return err
	}
	if s.Style != "" && slices.ContainsFunc(s.Countries, func(c Country) bool { return c.Code == "" }) {
		return fmt.Errorf("number style %q needs a country code", s.Style)
	}
	if s.Seed < 0 || s.Seed > 1<<53 {
		return fmt.Errorf("seed must be between 0 and %d", int64(1)<<53)
	}
	if s.Seed == 0 {
		var b [8]byte
		rand.Read(b[:])
		s.Seed = int64(binary.LittleEndian.Uint32(b[:])) + 1
	}
	if len(s.Exclude) > MaxExclusions {
		return fmt.Errorf("the exclusion list is limited to %d numbers", MaxExclusions)
	}
	if s.BaseDate == "" {
		s.BaseDate = time.Now().Format(time.DateOnly)
	}
	if _, err := time.Parse(time.DateOnly, s.BaseDate); err != nil {
		return fmt.Errorf("base date %q must look like 2026-01-31", s.BaseDate)
	}

	if err := s.normalizeLayout(def); err != nil {
		return err
	}

	for _, p := range []float64{s.Bad.Invalid, s.Bad.Duplicate, s.Bad.Blank, s.Bad.Content} {
		if !(p >= 0 && p <= 100) {
			return fmt.Errorf("bad-data percentages must be between 0 and 100")
		}
	}
	if s.Bad.Invalid+s.Bad.Duplicate+s.Bad.Blank > 100 {
		return fmt.Errorf("invalid, duplicate and blank percentages add up to more than 100")
	}

	for name, l := range map[string]List{"opt-out": s.OptOut, "blacklist": s.Blacklist} {
		if !(l.Percent >= 0 && l.Percent <= 100) {
			return fmt.Errorf("the %s percentage must be between 0 and 100", name)
		}
		if l.Extra < 0 || l.Extra > maxCount {
			return fmt.Errorf("the extra %s numbers must be between 0 and %d", name, maxCount)
		}
	}

	return s.normalizeOutput(def)
}

func (s *Spec) normalizeLayout(def func(*string, string)) error {
	def(&s.Layout, "numbers")
	if err := oneOf("layout", s.Layout, "numbers", "message", "variables"); err != nil {
		return err
	}
	def(&s.PhoneHeader, "phone_number")
	if s.Layout == "message" {
		def(&s.MessageHeader, "message")
		def(&s.TemplateHeader, "template_id")
		def(&s.TemplateOrder, "rotate")
		if err := oneOf("template order", s.TemplateOrder, "rotate", "random"); err != nil {
			return err
		}
		if len(s.Templates) == 0 {
			return fmt.Errorf("add at least one message with its template ID")
		}
		if len(s.Templates) > 1000 {
			return fmt.Errorf("at most 1000 messages are allowed")
		}
		for i, t := range s.Templates {
			if strings.TrimSpace(t.Text) == "" {
				return fmt.Errorf("message %d is empty", i+1)
			}
			if utf8.RuneCountInString(t.Text) > MaxText || len(t.ID) > 200 {
				return fmt.Errorf("message %d is too long: use up to %d characters, and up to 200 for its template ID", i+1, MaxText)
			}
		}
	} else {
		s.Templates, s.TemplateOrder, s.MessageHeader, s.TemplateHeader, s.SMSLimits = nil, "", "", "", false
	}

	if s.Layout == "variables" && (len(s.Columns) < 2 || len(s.Columns) > 10) {
		return fmt.Errorf("the variables layout needs 2 to 10 variable columns, not %d", len(s.Columns))
	}
	if len(s.Columns) > 10 {
		return fmt.Errorf("at most 10 extra columns are allowed")
	}
	for i := range s.Columns {
		c := &s.Columns[i]
		def(&c.Header, fmt.Sprintf("var%d", i+1))
		def(&c.Type, "text")
		if err := oneOf("type of column "+c.Header, c.Type, columnTypes...); err != nil {
			return err
		}
		if utf8.RuneCountInString(c.Value) > MaxText {
			return fmt.Errorf("the text for column %s is longer than %d characters", c.Header, MaxText)
		}
		if c.Type != "name" && c.Type != "first_name" && c.Type != "last_name" {
			c.Lang = ""
		} else if languagesFor(c.Lang) == nil {
			return fmt.Errorf("column %s has an unknown language %q", c.Header, c.Lang)
		}
		switch c.Type {
		case "list":
			if len(c.Values) == 0 || len(c.Values) > 10000 {
				return fmt.Errorf("column %s needs a list of 1 to 10000 values", c.Header)
			}
			for _, v := range c.Values {
				if utf8.RuneCountInString(v) > MaxText {
					return fmt.Errorf("a list value in column %s is longer than %d characters", c.Header, MaxText)
				}
			}
		case "url":
			def(&c.Value, "https://example.com/")
			if len(c.Value) > 500 {
				return fmt.Errorf("the URL for column %s is longer than 500 characters", c.Header)
			}
		case "date":
			def(&c.Value, "YYYY-MM-DD")
			if len(c.Value) > 50 {
				return fmt.Errorf("the date format for column %s is too long", c.Header)
			}
			c.bounds(0, 30)
		case "number":
			c.bounds(1, 1000)
		case "amount":
			c.bounds(100, 10000)
		case "otp":
			if c.Length == 0 {
				c.Length = 6
			}
		}
		if c.Length < 0 || c.Length > 20 {
			return fmt.Errorf("the length for column %s must be between 0 and 20", c.Header)
		}
		if c.Min != nil && (!(math.Abs(*c.Min) <= 1e12) || !(math.Abs(*c.Max) <= 1e12) || *c.Min > *c.Max) {
			return fmt.Errorf("column %s needs a minimum no larger than its maximum, both within 1000000000000", c.Header)
		}
		if c.Type == "date" && (math.Abs(*c.Min) > 100000 || math.Abs(*c.Max) > 100000) {
			return fmt.Errorf("dates in column %s must be within 100000 days", c.Header)
		}
	}
	for _, h := range s.Headers() {
		if utf8.RuneCountInString(h) > 255 {
			return fmt.Errorf("headers are limited to 255 characters")
		}
	}
	return nil
}

func (c *Column) bounds(lo, hi float64) {
	if c.Min == nil {
		c.Min = &lo
	}
	if c.Max == nil {
		hi = max(hi, *c.Min)
		c.Max = &hi
	}
}

func (s *Spec) normalizeOutput(def func(*string, string)) error {
	if len(s.Formats) == 0 {
		s.Formats = []string{"csv"}
	}
	seen := map[string]bool{}
	for _, f := range s.Formats {
		if err := oneOf("format", f, knownFormats...); err != nil {
			return err
		}
		if seen[f] {
			return fmt.Errorf("format %s is listed twice", f)
		}
		seen[f] = true
	}
	if s.RowsPerFile < 0 {
		return fmt.Errorf("rows per file cannot be negative")
	}
	if s.Delimiter == "" {
		s.Delimiter = ","
	}
	if err := oneOf("delimiter", s.Delimiter, ",", ";", "\t", "|"); err != nil {
		return err
	}
	return nil
}

// Headers returns the column titles in output order.
func (s *Spec) Headers() []string {
	h := []string{s.PhoneHeader}
	if s.Layout == "message" {
		h = append(h, s.MessageHeader, s.TemplateHeader)
	}
	for _, c := range s.Columns {
		h = append(h, c.Header)
	}
	return h
}
