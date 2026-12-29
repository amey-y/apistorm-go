// Package sms knows the rules of text messages.
package sms

import "unicode/utf16"

const (
	basic = "@£$¥èéùìòÇ\nØø\rÅåΔ_ΦΓΛΩΠΨΣΘΞÆæßÉ !\"#¤%&'()*+,-./0123456789:;<=>?¡ABCDEFGHIJKLMNOPQRSTUVWXYZÄÖÑÜ§¿abcdefghijklmnopqrstuvwxyzäöñüà"
	extra = "\f^{}\\[~]|€" // these need two places
)

var width = func() map[rune]int {
	m := map[rune]int{}
	for _, r := range basic {
		m[r] = 1
	}
	for _, r := range extra {
		m[r] = 2
	}
	return m
}()

// Text describes how a message is sent.
type Text struct {
	Encoding string `json:"encoding"` // GSM-7 or UCS-2
	Units    int    `json:"units"`    // places used: septets or 16-bit units
	Segments int    `json:"segments"`
	PerPart  int    `json:"perPart"` // places in each segment
	Left     int    `json:"left"`    // places left in the last segment
	Unusual  string `json:"unusual"` // the characters that make UCS-2 necessary
}

// Measure counts the segments of a message. Characters that need two places are never split.
func Measure(s string) Text {
	t := Text{Encoding: "GSM-7"}
	seen := map[rune]bool{}
	sizes := make([]int, 0, len(s))
	for _, r := range s {
		w := width[r]
		if w == 0 && !seen[r] && len(seen) < 50 {
			seen[r] = true
			t.Unusual += string(r)
		}
		sizes = append(sizes, w)
		t.Units += w
	}
	single, part := 160, 153
	if t.Unusual != "" {
		t.Encoding, t.Units, single, part = "UCS-2", 0, 70, 67
		for i, r := range []rune(s) {
			sizes[i] = max(utf16.RuneLen(r), 1)
			t.Units += sizes[i]
		}
	}
	t.PerPart = single
	if t.Units <= single {
		if t.Units > 0 {
			t.Segments = 1
		}
		t.Left = single - t.Units
		return t
	}
	t.PerPart, t.Segments, t.Left = part, 1, part
	for _, w := range sizes {
		if t.Left < w {
			t.Segments++
			t.Left = part
		}
		t.Left -= w
	}
	return t
}
