package sms

import "strings"

const esc = 0x1B

// codes of the characters in extra, in the same order
var extraCodes = []byte{0x0A, 0x14, 0x28, 0x29, 0x2F, 0x3C, 0x3D, 0x3E, 0x40, 0x65}

var (
	toGSM   = map[rune][]byte{}
	fromGSM [128]rune
	fromExt = map[byte]rune{}
)

func init() {
	i := byte(0)
	for _, r := range basic {
		if i == esc {
			i++
		}
		toGSM[r], fromGSM[i] = []byte{i}, r
		i++
	}
	fromGSM[esc] = ' '
	n := 0
	for _, r := range extra {
		toGSM[r], fromExt[extraCodes[n]] = []byte{esc, extraCodes[n]}, r
		n++
	}
}

// Septets returns the GSM 7-bit code of every character, one septet per byte. Unknown characters become "?".
func Septets(s string) []byte {
	out := make([]byte, 0, len(s))
	for _, r := range s {
		if c, ok := toGSM[r]; ok {
			out = append(out, c...)
		} else {
			out = append(out, '?')
		}
	}
	return out
}

// Text7 reads GSM 7-bit codes, one septet per byte.
func Text7(b []byte) string {
	var sb strings.Builder
	for i := 0; i < len(b); i++ {
		c := b[i] & 0x7F
		if c == esc && i+1 < len(b) {
			i++
			if r, ok := fromExt[b[i]&0x7F]; ok {
				sb.WriteRune(r)
				continue
			}
			c = b[i] & 0x7F // unknown extensions are shown as the basic character
		}
		sb.WriteRune(fromGSM[c])
	}
	return sb.String()
}

// Pack puts 8 septets into 7 bytes. fill is the number of empty bits at the start, used after a user data header.
func Pack(septets []byte, fill int) []byte {
	out := make([]byte, 0, (len(septets)*7+fill+7)/8)
	acc, n := uint(0), fill
	for _, s := range septets {
		acc |= uint(s&0x7F) << n
		for n += 7; n >= 8; n -= 8 {
			out = append(out, byte(acc))
			acc >>= 8
		}
	}
	if n > 0 {
		out = append(out, byte(acc))
	}
	return out
}

// Unpack is the reverse of Pack. A last septet that consists of fill bits only is dropped.
func Unpack(b []byte, fill int) []byte {
	var out []byte
	acc, n := uint(0), -fill
	for i, x := range b {
		if i == 0 && fill > 0 {
			acc, n = uint(x)>>fill, 8-fill
		} else {
			acc |= uint(x) << n
			n += 8
		}
		for ; n >= 7; n -= 7 {
			out = append(out, byte(acc&0x7F))
			acc >>= 7
		}
	}
	if (len(b)*8-fill)%7 == 0 && len(out) > 0 && out[len(out)-1] == 0 {
		out = out[:len(out)-1] // "@" and fill bits look the same; a message rarely ends with @ at this place
	}
	return out
}
