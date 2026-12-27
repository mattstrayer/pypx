package goopy

import (
	"bytes"
	"context"
	"fmt"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// The targets run arbitrary source through the extractor and the package resolver.
// The engine finds panics and, with the stack limited as it is in the hostile-source
// tests, the unbounded recursion that ends the process. Time and allocation have
// oracles, because quadratic work is a denial of service too. Real source allocates
// at most 132 bytes per byte of input (datetime.py in the standard library), so the
// limit is six times that.
const (
	fuzzAllocPerByte = 800
	fuzzTimeBase     = 5 * time.Second
	fuzzTimePerByte  = 5 * time.Microsecond
)

func fuzzBounded(t *testing.T, size int, f func()) {
	t.Helper()
	old := debug.SetMaxStack(adversarialStack)
	defer debug.SetMaxStack(old)
	bounded(t, size, fuzzTimeBase+time.Duration(size)*fuzzTimePerByte, fuzzAllocPerByte, f)
}

// moduleSeeds are small sources of each hostile shape, and one ordinary module. The
// engine grows them: a chain of two thousand links becomes a hundred thousand by
// repeating a slice of itself.
func moduleSeeds() []string {
	seeds := []string{
		"\"\"\"Doc.\"\"\"\n__all__ = ['f', 'C']\nclass C(Base):\n    \"\"\"Doc.\n\n    Args:\n        x: the x\n    \"\"\"\n    x: int = 0\n    @property\n    def p(self): return 1\n    @p.setter\n    def p(self, v): pass\ndef f(a: int, *b: str, c=None, **d) -> list[int]: ...\n",
		"if a:\n    pass\n" + strings.Repeat("elif a:\n    pass\n", 300),
		"x = [" + strings.Repeat("1,", 25_000) + "]\n",
		"__all__ = [" + strings.Repeat("'a',", 25_000) + "]\n",
		"x: " + strings.Repeat("List[", 80) + "int" + strings.Repeat("]", 80) + "\n",
		strings.Repeat("a\n", 5_000),
	}
	for _, src := range chainSources(2_000) {
		seeds = append(seeds, src)
	}
	for _, src := range quadraticSources(300) {
		seeds = append(seeds, src)
	}
	return seeds
}

// FuzzExtractModule runs one source through the whole of ExtractModule.
func FuzzExtractModule(f *testing.F) {
	for _, src := range moduleSeeds() {
		f.Add([]byte(src))
	}
	f.Fuzz(func(t *testing.T, src []byte) {
		fuzzBounded(t, len(src), func() { ExtractModule("m", src) })
	})
}

// FuzzExtractPackage splits the input on "#---" lines into the files of a package:
// the first is its __init__.py, the others are modules, and one that starts with
// "#pyi" is a stub. It runs the resolver, which follows star imports, re-exports and
// base classes across the files.
func FuzzExtractPackage(f *testing.F) {
	for _, files := range [][]string{
		{"from .a import *\nfrom .b import C\n", "__all__ = ['A']\nclass A: pass\n", "from .a import A\nclass C(A):\n    def __init__(self, x): pass\n"},
		{"from .a import *\n", "from .b import *\n", "from .c import *\n", "from .a import *\nclass C: pass\n"},
		{"", "class A:\n    def m(self): pass\n", "#pyi\nclass A:\n    def m(self) -> int: ...\n"},
		{"from .a import x as y\nfrom .a import *\n__all__ = ['y'] + a.__all__\n", "x = 1\n__all__ = ['x']\n"},
	} {
		f.Add([]byte(strings.Join(files, "\n#---\n")))
	}
	var chain []string
	for i := range 40 {
		chain = append(chain, fmt.Sprintf("from .m%d import *\n__all__ = ['n%d']\nn%d = 1\n", i+2, i, i))
	}
	f.Add([]byte(strings.Join(chain, "\n#---\n")))

	f.Fuzz(func(t *testing.T, data []byte) {
		parts := bytes.SplitN(data, []byte("\n#---\n"), 64)
		files := make(map[string][]byte, len(parts))
		for i, part := range parts {
			name := fmt.Sprintf("pkg/m%d.py", i)
			if i == 0 {
				name = "pkg/__init__.py"
			}
			if rest, ok := bytes.CutPrefix(part, []byte("#pyi\n")); ok {
				name, part = name+"i", rest
			}
			files[name] = part
		}
		fuzzBounded(t, len(data), func() {
			ExtractPackage(context.Background(), "pkg", files, []string{"pkg"})
		})
	})
}
