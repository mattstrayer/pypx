package parser

import (
	"testing"

	"github.com/pypx/goopy/ast"
)

func stringConstant(t *testing.T, src string) *ast.Constant {
	t.Helper()
	p := New([]byte(src))
	mod := p.Parse()
	es, ok := mod.Body[0].(*ast.ExprStmt)
	if !ok {
		t.Fatalf("%q: first statement is %T", src, mod.Body[0])
	}
	c, ok := es.Value.(*ast.Constant)
	if !ok {
		t.Fatalf("%q: value is %T", src, es.Value)
	}
	return c
}

// Source: the values come from CPython 3.14 evaluating the same literals,
// which is what ast.get_docstring(clean=False) reports. goopy returned the text
// between the quotes, so numpy and pandas docstrings showed stray backslashes.
func TestStringLiteralValueDecodesEscapes(t *testing.T) {
	tests := []struct {
		name, src, want string
	}{
		{"single-character escapes", `"a\nb\tc\\d\"e\'f"`, "a\nb\tc\\d\"e'f"},
		{"triple quoted docstring", `"""Line one.\n\nTab:\tend. Backslash: \\ quote: \" unicode: \u00e9"""`, "Line one.\n\nTab:\tend. Backslash: \\ quote: \" unicode: é"},
		{"line continuation joins lines", "\"\"\"first \\\nsecond\"\"\"", "first second"},
		{"hex octal and wide unicode", `"\x41\101\U0001F600"`, "AA😀"},
		{"control characters", `"\a\b\f\v\r"`, "\a\b\f\v\r"},
		{"unknown escape keeps the backslash", `"\d+\.\w"`, `\d+\.\w`},
		{"named unicode is left as written", `"\N{BULLET} item"`, `\N{BULLET} item`},
		{"malformed hex is left as written", `"\xZZ"`, `\xZZ`},
		{"raw string is not decoded", `r"\d+\n"`, `\d+\n`},
		{"raw prefix in either case", `R'\\'`, `\\`},
		{"bytes keep their source text", `b"\n"`, `\n`},
		{"f-string keeps its source text", `f"{x}\n"`, `{x}\n`},
		{"adjacent literals decode one by one", `"a\n" r"b\n" "c\t"`, "a\nb\\nc\t"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stringConstant(t, tt.src).Value; got != tt.want {
				t.Errorf("Value = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStringLiteralKeepsSourceText(t *testing.T) {
	c := stringConstant(t, `"a\nb"`)
	if c.Lit != `"a\nb"` {
		t.Errorf("Lit = %q, want the literal as written", c.Lit)
	}
}
