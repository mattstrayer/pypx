package lexer

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf8"
)

// codingLine matches the encoding declaration of PEP 263.
var codingLine = regexp.MustCompile(`^[ \t\f]*#.*?coding[:=][ \t]*([-_.a-zA-Z0-9]+)`)

// cp1252High maps bytes 0x80 to 0x9f of Windows-1252. The five bytes the code
// page leaves unassigned map to the control character of the same value, which
// is what a lenient decoder does.
var cp1252High = [32]rune{
	0x20AC, 0x0081, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
	0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0x008D, 0x017D, 0x008F,
	0x0090, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0x009D, 0x017E, 0x0178,
}

// DecodeSource converts source that declares a Latin-1 or Windows-1252 coding
// (PEP 263) to UTF-8, which the lexer reads. Other source comes back unchanged:
// a declaration of UTF-8 needs no work, and the lexer cannot read other
// encodings. Python looks for the declaration only in the first two lines, and
// the second counts only if the first holds no code.
func DecodeSource(src []byte) []byte {
	if isASCII(src) {
		return src
	}
	enc := declaredEncoding(src)
	switch enc {
	case "latin-1", "iso-8859-1", "iso8859-1", "8859", "cp819", "latin", "latin1", "l1":
		return decodeSingleByte(src, nil)
	case "cp1252", "windows-1252":
		return decodeSingleByte(src, &cp1252High)
	}
	return src
}

func isASCII(b []byte) bool {
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// declaredEncoding returns the normalized name PEP 263 finds, or "".
func declaredEncoding(src []byte) string {
	src = bytes.TrimPrefix(src, []byte("\xef\xbb\xbf"))
	for range 2 {
		line, rest, _ := bytes.Cut(src, []byte("\n"))
		if m := codingLine.FindSubmatch(line); m != nil {
			return strings.ToLower(strings.ReplaceAll(string(m[1]), "_", "-"))
		}
		if trimmed := bytes.TrimLeft(line, " \t\f\r"); len(trimmed) > 0 && trimmed[0] != '#' {
			return ""
		}
		src = rest
	}
	return ""
}

// decodeSingleByte reads every byte as one character: Latin-1 when high is nil,
// else Windows-1252, which differs from it in 0x80 to 0x9f.
func decodeSingleByte(src []byte, high *[32]rune) []byte {
	out := make([]byte, 0, len(src)+len(src)/8)
	for _, b := range src {
		r := rune(b)
		if high != nil && b >= 0x80 && b <= 0x9f {
			r = high[b-0x80]
		}
		out = utf8.AppendRune(out, r)
	}
	return out
}
