package extractor

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pypx/goopy/model"
)

// typeShape lists the kind and source text of every node of a type, depth first. A
// node's Raw is the text of that node alone, so it is checked at every level.
func typeShape(t *model.TypeExpr, depth int, b *strings.Builder) {
	fmt.Fprintf(b, "%s%s %s\n", strings.Repeat(" ", depth), t.Kind, t.Raw)
	for _, c := range t.Args {
		typeShape(c, depth+1, b)
	}
	for _, c := range t.Elements {
		typeShape(c, depth+1, b)
	}
	if t.Returns != nil {
		typeShape(t.Returns, depth+1, b)
	}
}

// Each node of an annotation takes its Raw from the one rendering of the whole
// annotation. The shapes are what the extractor produced before it rendered once,
// for annotations whose parentheses, unions and unpacking make a node's text differ
// from its source.
func TestTypeNodesKeepTheirOwnText(t *testing.T) {
	for _, tc := range []struct{ ann, want string }{
		{"Optional[(int | str)]", "optional Optional[int | str]\n union int | str\n  name int\n  name str\n"},
		{"Union[int, (str, bytes)]", "union Union[int, (str, bytes)]\n name int\n tuple (str, bytes)\n  name str\n  name bytes\n"},
		{"tuple[*Ts]", "generic tuple[*Ts]\n unpack *Ts\n  name Ts\n"},
		{"Annotated[int, (1, 2)]", "generic Annotated[int, (1, 2)]\n name int\n tuple (1, 2)\n  literal 1\n  literal 2\n"},
		{"(int | str) | None", "union int | str | None\n name int\n name str\n none None\n"},
		{"List[a := b]", "generic List[(a := b)]\n name (a := b)\n"},
		{"List[lambda: int]", "generic List[lambda: int]\n name lambda: int\n"},
		{"Callable[..., (int)]", "callable Callable[..., int]\n name int\n"},
		{"Optional[Dict[str, Callable[[int], List[(a | b)]]]]", "optional Optional[Dict[str, Callable[[int], List[a | b]]]]\n generic Dict[str, Callable[[int], List[a | b]]]\n  name str\n  callable Callable[[int], List[a | b]]\n   name int\n   generic List[a | b]\n    union a | b\n     name a\n     name b\n"},
	} {
		m := extract("def f(p: " + tc.ann + "): pass\n")
		var b strings.Builder
		typeShape(m.Functions[0].Parameters[0].Type, 0, &b)
		if got := b.String(); got != tc.want {
			t.Errorf("%s:\ngot\n%s\nwant\n%s", tc.ann, got, tc.want)
		}
	}
}

// __all__ is edited by statements in order. A name that is removed and added again
// takes its place at the end, and removing one that is absent changes nothing. The
// results are what the extractor produced before its list kept an index.
func TestExportListEdits(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want []string
	}{
		{"__all__ = ['a', 'b', 'a']\n", []string{"a", "b"}},
		{"__all__ = ['a', 'b', 'a']\n__all__.remove('a')\n", []string{"b"}},
		{"__all__ = ['a', 'b']\n__all__.remove('a')\n__all__ += ['a']\n__all__.append('c')\n", []string{"b", "a", "c"}},
		{"__all__ = ['a']\n__all__ += ['b', 'c']\n__all__.extend(['d'])\n__all__.remove('b')\n", []string{"a", "c", "d"}},
		{"__all__ = []\n__all__.append('x')\n__all__.remove('y')\n", []string{"x"}},
		{"__all__ = ['a', 'b']\n__all__.remove('a')\n__all__.append('a')\n__all__.remove('b')\n", []string{"a"}},
		{"__all__ = ('a', 'b')\n__all__ = __all__ + ('c',)\n", []string{"a", "b", "c"}},
		{"__all__ = ['a']\n__all__ = ['b']\n", []string{"b"}},
	} {
		m := extract(tc.src)
		if m.Exports == nil || !slices.Equal(m.Exports.Names, tc.want) {
			t.Errorf("%q: got %+v, want names %v", tc.src, m.Exports, tc.want)
		}
	}
}
