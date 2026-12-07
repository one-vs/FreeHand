package tool

import (
	"strconv"
	"unicode/utf8"
)

// TruncateMiddle keeps the first limit/2 and the last limit-limit/2
// characters of text and replaces the middle with a marker naming how many
// characters were removed and, if fullPath is set, where the full output is.
// Lengths count Unicode code points. limit <= 0 disables truncation.
func TruncateMiddle(text string, limit int, fullPath string) string {
	n := utf8.RuneCountInString(text)
	if limit <= 0 || n <= limit {
		return text
	}
	head := limit / 2
	tail := limit - head
	removed := n - head - tail
	where := ""
	if fullPath != "" {
		where = "; full output: " + fullPath
	}
	hb := byteOffset(text, head)
	tb := byteOffset(text, n-tail)
	return text[:hb] + "\n…[" + strconv.Itoa(removed) + " chars truncated" + where + "]…\n" + text[tb:]
}

// byteOffset returns the byte index of the n-th rune of s.
func byteOffset(s string, n int) int {
	i := 0
	for ; n > 0 && i < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return i
}

// decodeReplace decodes b as UTF-8, replacing each invalid byte with U+FFFD.
func decodeReplace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	out := make([]rune, 0, len(b))
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		out = append(out, r)
		b = b[size:]
	}
	return string(out)
}
