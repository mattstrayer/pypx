package goopy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/pypx/goopy/parser"
)

// skipBodiesSources are Python inputs whose function bodies hold what a skipping
// parser must tell apart: a docstring, "self.x" assignments in __init__, one-line
// bodies, nested blocks and defs, and the statements that follow a skipped body.
var skipBodiesSources = map[string]string{
	"docstring then code": `
def load(path, *, strict=False):
    """Load a file.

    Args:
        path: where.
    """
    with open(path) as f:
        for line in f:
            if line:
                yield line
    return None

def after(x: int) -> int:
    """After."""
    return x
`,
	"one line bodies": `
def a(): "doc a"; x = 1
def b(): "doc b"
def c(): pass; "not a docstring"
def d(): return 1
class K:
    def m(self): "doc m"; return 2
    def n(self): ...
`,
	"nested defs and classes in a body": `
def outer():
    """Outer."""
    def inner():
        """Inner."""
        class Deep:
            def deeper(self):
                """Deeper."""
                return 1
        return Deep
    class Local:
        x: int = 1
    return inner

def public():
    """Public."""
`,
	"first statement is not a docstring": `
def f():
    x = 1
    """Not a docstring."""
    return x

def g():
    if True:
        """In an if."""
        pass
    return 1
`,
	"init attributes": `
class Point:
    """A point."""

    def __init__(self, x: int, y: int = 0):
        """Make a point."""
        self.x = x
        self.y: int = y
        self._private = 1
        if x:
            self.late = 2
        for i in range(3):
            self.inloop = i
        self.z: float
        other.thing = 3

    def move(self, dx):
        """Move."""
        self.x += dx
        self.moved = True
`,
	"properties and decorators": `
class Box:
    @property
    def size(self) -> int:
        """The size."""
        return self._size

    @size.setter
    def size(self, value: int) -> None:
        self._size = value

    @staticmethod
    def make() -> "Box":
        """Make one."""
        return Box()

    @overload
    def get(self, key: str) -> str: ...
    @overload
    def get(self, key: int) -> int: ...
    def get(self, key):
        """Get."""
        return key
`,
	"async and lambdas and comprehensions": `
async def fetch(url: str) -> bytes:
    """Fetch."""
    async with session() as s:
        async for chunk in s.get(url):
            data = [c for c in chunk if c]
            handler = lambda x: (x,
                                 x)
    return b""

def compose(*fns):
    """Compose."""
    return lambda x: x
`,
	"multiline strings and continuations in a body": `
def f():
    """First."""
    text = """
def not_a_def():
    pass
"""
    total = 1 + \
        2
    items = {
        "a": 1,
            "b": 2,
    }
    return text, total, items

def g():
    """G."""
`,
	"deep dedent at end of file without newline": `
class A:
    class B:
        def f(self):
            """F."""
            if True:
                if True:
                    return 1`,
	"tabs": "def f():\n\t\"\"\"Tab.\"\"\"\n\tif 1:\n\t\treturn 1\n\ndef g():\n\t\"\"\"G.\"\"\"\n",
	"conditional definitions": `
if sys.version_info >= (3, 12):
    def f():
        """New."""
        return 1
else:
    def f():
        """Old."""
        return 0

try:
    from x import y
except ImportError:
    def y():
        """Fallback."""
        raise NotImplementedError
`,
	"match and try in a body": `
def f(cmd):
    """F."""
    match cmd:
        case [a, b]:
            return a
        case {"k": v}:
            return v
        case _:
            pass
    try:
        pass
    except* ValueError:
        pass
    finally:
        pass
`,
	"type aliases and generics": `
type Pair[T] = tuple[T, T]

def first[T](pair: Pair[T]) -> T:
    """First."""
    a, b = pair
    return a

class Stack[T]:
    def push(self, item: T) -> None:
        """Push."""
        self.items.append(item)
`,
	"dunder all next to bodies": `
__all__ = ["f"]

def f():
    """F."""
    __all__ += ["g"]
    return 1
`,
	"empty and odd bodies": `
def a(): pass
def b():
    pass
def c():
    ...
def d(
    x,
    y,
):
    """D."""
`,
	// The parser slices the source by token offsets, so a skipping parser must
	// decode a coding declaration the way the plain one does.
	"latin-1 source": "# -*- coding: latin-1 -*-\ndef f():\n    \"\"\"Caf\xe9.\"\"\"\n    x = \"\xe9\"\n    return x\n\ndef g():\n    \"\"\"G\xe9.\"\"\"\n",
	"attribute docstrings": `
LIMIT = 10
"""The limit."""

class Conn:
    retries: int = 3
    """How often to retry."""

    def __init__(self, host):
        """Connect."""
        self.host = host
        """The host."""
        self.port = 80
        """The port."""
        self.plain = 1

    def reset(self):
        """Reset."""
        self.state = 0
        """Not a documented attribute."""
`,
	"unterminated body": "def f():\n    \"\"\"Doc.\"\"\"\n    x = (1,\n",
	"stray indent":      "def f():\n    \"\"\"Doc.\"\"\"\n    x = 1\n        y = 2\n    z = 3\n\ndef g():\n    \"\"\"G.\"\"\"\n",
}

// TestSkipFunctionBodiesKeepsOutput checks the intent of the goopy-speed change:
// a package extraction skips function bodies and its output does not change. The
// inputs are the cases above plus the repository's own Python test data.
func TestSkipFunctionBodiesKeepsOutput(t *testing.T) {
	sources := map[string]string{}
	for k, v := range skipBodiesSources {
		sources[k] = v
	}
	for _, dir := range []string{"internal/testdata", "internal/conformance/testdata"} {
		paths, err := filepath.Glob(filepath.Join(dir, "*.py"))
		if err != nil || len(paths) == 0 {
			t.Fatalf("no Python files in %s: %v", dir, err)
		}
		for _, p := range paths {
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			sources[p] = string(data)
		}
	}
	for name, src := range sources {
		t.Run(name, func(t *testing.T) {
			full, fullErrs := extractModule(context.Background(), "m", []byte(src), parser.Options{})
			skipped, skipErrs := extractModule(context.Background(), "m", []byte(src), parser.Options{SkipFunctionBodies: true})
			if !reflect.DeepEqual(full, skipped) {
				want, _ := json.MarshalIndent(full, "", " ")
				got, _ := json.MarshalIndent(skipped, "", " ")
				t.Fatalf("skipping bodies changed the output\nfull:\n%s\nskipped:\n%s", want, got)
			}
			if len(skipErrs) > len(fullErrs) {
				t.Errorf("skipping bodies reported more parse errors: %d, full parse %d", len(skipErrs), len(fullErrs))
			}
		})
	}
}

// TestSkipFunctionBodiesDecodesCodingDeclaration holds the skipping parser to the
// extractor's rule that a file declaring latin-1 reads as latin-1. Comparing with
// the full parse cannot show it, since both parses would decode wrongly together.
func TestSkipFunctionBodiesDecodesCodingDeclaration(t *testing.T) {
	src := []byte("# -*- coding: latin-1 -*-\ndef f():\n    \"\"\"Caf\xe9.\"\"\"\n    return 1\n")
	mod, errs := extractModule(context.Background(), "m", src, parser.Options{SkipFunctionBodies: true})
	if len(errs) != 0 || len(mod.Functions) != 1 {
		t.Fatalf("errors %v, functions %d, want none and 1", errs, len(mod.Functions))
	}
	if got, want := mod.Functions[0].Docstring.Text, "Café."; got != want {
		t.Errorf("docstring = %q, want %q", got, want)
	}
}

// TestSkipFunctionBodiesSkipsErrorsInBodies pins the one visible difference: a
// parse error inside a skipped statement is not counted, so Stats.Errors and
// FilesWithErrors do not see it.
func TestSkipFunctionBodiesSkipsErrorsInBodies(t *testing.T) {
	src := []byte("def f():\n    \"\"\"Doc.\"\"\"\n    x = = 1\n\ndef g(): pass\n")
	_, fullErrs := extractModule(context.Background(), "m", src, parser.Options{})
	mod, skipErrs := extractModule(context.Background(), "m", src, parser.Options{SkipFunctionBodies: true})
	if len(fullErrs) == 0 {
		t.Fatal("the full parse found no error in the body, so the case proves nothing")
	}
	if len(skipErrs) != 0 {
		t.Errorf("skipping bodies reported %d parse errors, want 0", len(skipErrs))
	}
	if len(mod.Functions) != 2 {
		t.Errorf("functions after the broken body: %d, want 2", len(mod.Functions))
	}
}

// FuzzSkipFunctionBodies looks for a source whose extraction differs when bodies
// are skipped, apart from the parse errors that skipped statements no longer count.
func FuzzSkipFunctionBodies(f *testing.F) {
	for _, src := range skipBodiesSources {
		f.Add([]byte(src))
	}
	f.Fuzz(func(t *testing.T, src []byte) {
		full, fullErrs := extractModule(context.Background(), "m", src, parser.Options{})
		skipped, _ := extractModule(context.Background(), "m", src, parser.Options{SkipFunctionBodies: true})
		if len(fullErrs) == 0 && !reflect.DeepEqual(full, skipped) {
			t.Fatalf("a source that parses cleanly extracts differently with bodies skipped:\n%q", src)
		}
	})
}
