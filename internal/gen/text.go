package gen

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var firstNames = strings.Fields(`Aarav Aditi Aisha Ajay Amit Ananya Anil Arjun Asha Deepa Dev Divya Farhan Gaurav Isha
Karan Kavya Kiran Lakshmi Manish Meera Mohan Neha Nikhil Pooja Priya Rahul Ravi Rohan Sana Sanjay Sneha Sunita Tara Varun Vikram
Alice Ben Carlos Chloe Daniel Elena Emma Fatima Grace Hassan Ivan James Julia Kenji Laura Liam Lucas Maria Mei Noah Nora Olivia
Omar Paul Rosa Samuel Sofia Thomas Wei Yusuf Zara`)

var lastNames = strings.Fields(`Agarwal Bhat Chauhan Chopra Das Desai Gupta Iyer Jain Joshi Kapoor Khan Kulkarni Kumar Mehta
Menon Mishra Nair Patel Patil Rao Reddy Shah Sharma Singh Verma Yadav Ali Brown Chen Clark Costa Davis Diaz Evans Fischer Garcia
Haddad Ivanov Johnson Kim Lee Lopez Martin Meyer Miller Moreau Nguyen Okafor Rossi Santos Silva Smith Tanaka Taylor Weber Wilson
Wong Young`)

type field struct {
	kind   string // "" is literal text
	lit    []byte
	arg    int
	lo, hi float64
	list   []string
	langs  []Language
	parts  []field // text with placeholders
}

var placeholderRe = regexp.MustCompile(`\{(number|seq|name|first_name|last_name|otp|rand|amount|int|date|time|url|uuid)(?::(\d{1,2}|[a-z]{2,3}))?\}`)

// parseText splits text into literals and placeholders. Anything in braces that is not a known
// placeholder, such as {#var#}, stays as typed.
func parseText(s string) []field {
	var out []field
	last := 0
	for _, m := range placeholderRe.FindAllStringSubmatchIndex(s, -1) {
		f := field{kind: s[m[2]:m[3]], langs: languagesFor("")}
		if m[4] >= 0 {
			var err error
			if f.arg, err = strconv.Atoi(s[m[4]:m[5]]); err != nil { // a language, which only names have
				f.langs = languagesFor(s[m[4]:m[5]])
				if f.langs == nil || !strings.HasSuffix(f.kind, "name") {
					continue
				}
			}
			f.arg = min(f.arg, 20)
		}
		if m[0] > last {
			out = append(out, field{lit: []byte(s[last:m[0]])})
		}
		switch f.kind {
		case "otp", "rand":
			f.kind = "otp"
			if f.arg == 0 {
				f.arg = 6
			}
		case "int":
			f.kind, f.lo, f.hi = "int", 1, 1000
		case "amount":
			f.lo, f.hi = 100, 10000
		case "date":
			f.lit, f.lo, f.hi = []byte("2006-01-02"), 0, 30
		case "url":
			f.lit = []byte("https://example.com/")
		}
		out = append(out, f)
		last = m[1]
	}
	if last < len(s) || len(out) == 0 {
		out = append(out, field{lit: []byte(s[last:])})
	}
	return out
}

var dateTokens = strings.NewReplacer("YYYY", "2006", "YY", "06", "MMM", "Jan", "MM", "01", "DD", "02")

func columnField(c *Column) field {
	f := field{kind: c.Type, arg: c.Length, list: c.Values, langs: languagesFor(c.Lang)}
	if c.Min != nil {
		f.lo, f.hi = *c.Min, *c.Max
	}
	switch c.Type {
	case "text":
		f.parts = parseText(c.Value)
	case "number":
		f.kind = "int"
	case "date":
		f.lit = []byte(dateTokens.Replace(c.Value))
	case "url":
		f.lit = []byte(c.Value)
	}
	return f
}

const (
	alnum = "abcdefghijklmnopqrstuvwxyz0123456789"
	hexa  = "0123456789abcdef"
)

func appendPadded(dst []byte, v int64, width int) []byte {
	var tmp [20]byte
	b := strconv.AppendInt(tmp[:0], v, 10)
	for i := len(b); i < width; i++ {
		dst = append(dst, '0')
	}
	return append(dst, b...)
}

func (f *field) append(dst []byte, r *rng, row int64, phone []byte, base time.Time) []byte {
	switch f.kind {
	case "":
		return append(dst, f.lit...)
	case "text":
		for i := range f.parts {
			dst = f.parts[i].append(dst, r, row, phone, base)
		}
	case "number":
		return append(dst, phone...)
	case "seq":
		return appendPadded(dst, row+1, f.arg)
	case "name", "first_name", "last_name":
		l := &f.langs[0]
		if len(f.langs) > 1 {
			l = &f.langs[r.intn(int64(len(f.langs)))]
		}
		if f.kind != "last_name" {
			dst = append(dst, l.first[r.intn(int64(len(l.first)))]...)
		}
		if f.kind == "name" {
			dst = append(dst, ' ')
		}
		if f.kind != "first_name" {
			dst = append(dst, l.last[r.intn(int64(len(l.last)))]...)
		}
	case "otp":
		for range f.arg {
			dst = append(dst, byte('0'+r.intn(10)))
		}
	case "int":
		lo, hi := int64(math.Ceil(f.lo)), int64(math.Floor(f.hi))
		return strconv.AppendInt(dst, lo+r.intn(hi-lo+1), 10)
	case "amount":
		lo, hi := int64(math.Round(f.lo*100)), int64(math.Round(f.hi*100))
		return strconv.AppendFloat(dst, float64(lo+r.intn(hi-lo+1))/100, 'f', 2, 64)
	case "date":
		days := int64(f.lo) + r.intn(int64(f.hi)-int64(f.lo)+1)
		return base.AddDate(0, 0, int(days)).AppendFormat(dst, string(f.lit))
	case "time":
		m := r.intn(24 * 60)
		dst = appendPadded(dst, m/60, 2)
		dst = append(dst, ':')
		return appendPadded(dst, m%60, 2)
	case "url":
		dst = append(dst, f.lit...)
		for range 7 {
			dst = append(dst, alnum[r.intn(int64(len(alnum)))])
		}
	case "list":
		return append(dst, f.list[r.intn(int64(len(f.list)))]...)
	case "uuid":
		for i := range 32 {
			if i == 8 || i == 12 || i == 16 || i == 20 {
				dst = append(dst, '-')
			}
			c := hexa[r.intn(16)]
			switch i {
			case 12:
				c = '4' // version
			case 16:
				c = hexa[8+r.intn(4)] // variant
			}
			dst = append(dst, c)
		}
	}
	return dst
}
