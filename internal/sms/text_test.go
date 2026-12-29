package sms

import (
	"strings"
	"testing"
)

func TestMeasure(t *testing.T) {
	for _, x := range []struct {
		text           string
		enc            string
		units, seg, on int
	}{
		{"", "GSM-7", 0, 0, 160}, {"Hello", "GSM-7", 5, 1, 155}, {strings.Repeat("a", 160), "GSM-7", 160, 1, 0}, {strings.Repeat("a", 161), "GSM-7", 161, 2, 145},
		{strings.Repeat("a", 306), "GSM-7", 306, 2, 0}, {strings.Repeat("a", 307), "GSM-7", 307, 3, 152}, {"€", "GSM-7", 2, 1, 158},
		{strings.Repeat("a", 152) + "€" + strings.Repeat("a", 10), "GSM-7", 164, 2, 141}, // the euro sign moves to the second part
		{"नमस्ते", "UCS-2", 6, 1, 64}, {strings.Repeat("ш", 70), "UCS-2", 70, 1, 0}, {strings.Repeat("ш", 71), "UCS-2", 71, 2, 63}, {"😀", "UCS-2", 2, 1, 68},
		{strings.Repeat("ш", 66) + "😀" + "шшш", "UCS-2", 71, 2, 62},
	} {
		if m := Measure(x.text); m.Encoding != x.enc || m.Units != x.units || m.Segments != x.seg || m.Left != x.on {
			t.Errorf("%.20q: %+v", x.text, m)
		}
	}
	if u := Measure("a’b’c–").Unusual; u != "’–" {
		t.Error(u)
	}
}
