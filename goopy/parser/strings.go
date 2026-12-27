package parser

import (
	"strings"
	"unicode/utf8"
)

// stringValue returns the value of one string literal: the text between its
// quotes, with escape sequences decoded as Python does. Raw strings, bytes and
// f-strings keep their source text, since nothing reads their value.
func stringValue(lit string) string {
	i := 0
	decode := true
	for i < len(lit) && isStringPrefixChar(lit[i]) {
		switch lit[i] {
		case 'r', 'R', 'b', 'B', 'f', 'F', 't', 'T':
			decode = false
		}
		i++
	}
	body := stripQuotes(lit)
	if !decode || !strings.Contains(body, `\`) {
		return body
	}
	return decodeEscapes(body)
}

// decodeEscapes decodes the escape sequences of a non-raw str literal. An escape
// Python rejects, such as "\xZZ", and "\N{name}", which needs the Unicode name
// table, stay as written.
func decodeEscapes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 == len(s) {
			b.WriteByte(c)
			continue
		}
		i++
		switch e := s[i]; e {
		case '\n':
		case '\r':
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
		case '\\', '\'', '"':
			b.WriteByte(e)
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte('\v')
		case '0', '1', '2', '3', '4', '5', '6', '7':
			n := int(e - '0')
			for k := 0; k < 2 && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '7'; k++ {
				i++
				n = n*8 + int(s[i]-'0')
			}
			b.WriteRune(rune(n))
		case 'x', 'u', 'U':
			digits := map[byte]int{'x': 2, 'u': 4, 'U': 8}[e]
			if r, ok := parseHexRune(s[i+1:], digits); ok {
				b.WriteRune(r)
				i += digits
			} else {
				b.WriteByte('\\')
				b.WriteByte(e)
			}
		default:
			b.WriteByte('\\')
			b.WriteByte(e)
		}
	}
	return b.String()
}

// parseHexRune reads exactly n hex digits from the start of s as a code point.
func parseHexRune(s string, n int) (rune, bool) {
	if len(s) < n {
		return 0, false
	}
	var r rune
	for _, c := range []byte(s[:n]) {
		var d byte
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, false
		}
		r = r<<4 | rune(d)
	}
	if !utf8.ValidRune(r) {
		return 0, false
	}
	return r, true
}
