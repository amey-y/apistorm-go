package gen

import (
	"slices"
	"unicode/utf8"
)

// SMS limits: a single message, or each part of a longer one once its header is counted.
const (
	gsmSingle, gsmPart = 160, 153
	ucsSingle, ucsPart = 70, 67
)

// SMSInfo describes how a message is sent. Units are septets for GSM-7 and UTF-16 units for Unicode.
type SMSInfo struct {
	Units   int  `json:"units"`
	Parts   int  `json:"parts"`
	Unicode bool `json:"unicode"`
}

// gsmASCII holds the GSM-7 length of each ASCII character, 0 when GSM-7 does not have it.
var gsmASCII = func() (t [utf8.RuneSelf]uint8) {
	for c := ' '; c <= '~'; c++ {
		t[c] = 1
	}
	t['\n'], t['\r'], t['`'] = 1, 1, 0
	for _, c := range "^{}\\[~]|\f" {
		t[c] = 2
	}
	return
}()

var gsmOther = func() map[rune]bool {
	m := map[rune]bool{}
	for _, c := range "£¥èéùìòÇØøÅåΔΦΓΛΩΠΨΣΘΞÆæßÉ¤¡ÄÖÑÜ§¿äöñüà" {
		m[c] = true
	}
	return m
}()

func gsmLen(r rune) int {
	switch {
	case r < utf8.RuneSelf:
		return int(gsmASCII[r])
	case r == '€':
		return 2
	case gsmOther[r]:
		return 1
	}
	return 0
}

func ucsLen(r rune) int {
	if r > 0xffff {
		return 2
	}
	return 1
}

// SMS counts the parts a message needs with the default GSM-7 alphabet, or Unicode when a
// character is missing from it. Characters that take two units are never split between parts.
func SMS(b []byte) SMSInfo {
	units, wide := 0, false
	for i := 0; i < len(b); {
		r, n := rune(b[i]), 1
		if r >= utf8.RuneSelf {
			r, n = utf8.DecodeRune(b[i:])
		}
		l := gsmLen(r)
		if l == 0 {
			return countParts(b, ucsLen, ucsSingle, ucsPart, true)
		}
		wide = wide || l == 2
		units += l
		i += n
	}
	if wide {
		return countParts(b, gsmLen, gsmSingle, gsmPart, false)
	}
	info := SMSInfo{Units: units}
	if units > gsmSingle {
		info.Parts = (units + gsmPart - 1) / gsmPart
	} else if units > 0 {
		info.Parts = 1
	}
	return info
}

func countParts(b []byte, length func(rune) int, single, part int, unicode bool) SMSInfo {
	info := SMSInfo{Parts: 1, Unicode: unicode}
	used := 0
	for i := 0; i < len(b); {
		r, n := utf8.DecodeRune(b[i:])
		l := length(r)
		if used+l > part {
			info.Parts++
			used = 0
		}
		used += l
		info.Units += l
		i += n
	}
	if info.Units <= single {
		info.Parts = 1
	}
	return info
}

// fitSMS pads a message to an exact limit. Step 0 to 3 picks the last length that fits the
// parts it already needs, one unit more, and the same two lengths with one more part.
func fitSMS(b []byte, step int64) []byte {
	const filler = " test"
	info := SMS(b)
	single, part := gsmSingle, gsmPart
	if info.Unicode {
		single, part = ucsSingle, ucsPart
	}
	parts := max(1, info.Parts) + int(step/2)
	target := single
	if parts > 1 {
		target = part * parts
	}
	missing := target + int(step%2) - info.Units
	if missing <= 0 {
		return b
	}
	b = slices.Grow(b, missing)
	for i := range missing {
		b = append(b, filler[i%len(filler)])
	}
	if b[len(b)-1] == ' ' { // a space at the end could be trimmed on import, which changes the length
		b[len(b)-1] = '.'
	}
	return b
}
