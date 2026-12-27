package goopy

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/pypx/goopy/internal/racebuild"
	"github.com/pypx/goopy/model"
	"github.com/pypx/goopy/wheel"
)

// Hostile sources from the audit of goopy: each is a few kilobytes of Python that
// used to end the whole process or hold its memory, and each runs here through the
// whole of ExtractModule. They share two oracles. Time and allocation are bounded
// against the size of the input, because a crash is not the only way these inputs
// hurt: a quadratic loop is a denial of service too. And the stack is small, so a
// walker that recurses once per link of a chain overflows it, which is a fatal
// error no recover catches.

// adversarialStack is the stack limit for these tests. The depth cap holds every
// walker to a small fraction of it, and a chain a hundred thousand links long would
// need far more.
const adversarialStack = 16 << 20

// runBounded extracts src as one module under a small stack and checks that the
// work stays within the bounds for an input of its size.
func runBounded(t *testing.T, src string, maxDuration time.Duration, maxAllocPerByte int) {
	t.Helper()
	old := debug.SetMaxStack(adversarialStack)
	defer debug.SetMaxStack(old)
	bounded(t, len(src), maxDuration, maxAllocPerByte, func() { ExtractModule("m", []byte(src)) })
}

// bounded runs f and checks that it took no longer, and allocated no more, than an
// input of the given size is allowed.
func bounded(t *testing.T, size int, maxDuration time.Duration, maxAllocPerByte int, f func()) {
	t.Helper()
	maxDuration *= racebuild.Slowdown
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	f()
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)

	if elapsed > maxDuration {
		t.Errorf("took %v for %d bytes, want at most %v", elapsed, size, maxDuration)
	}
	allocated := int(after.TotalAlloc - before.TotalAlloc)
	if limit := maxAllocPerByte*size + 8<<20; allocated > limit {
		t.Errorf("allocated %d bytes for %d bytes of input, want at most %d", allocated, size, limit)
	}
}

// chainSources returns one source per shape of left-grouped chain that the parser
// builds as a tree as deep as the chain is long.
func chainSources(n int) map[string]string {
	rep := strings.Repeat
	return map[string]string{
		"binop":     "x = a" + rep("+a", n) + "\n",
		"term":      "x = a" + rep("*a", n) + "\n",
		"shift":     "x = a" + rep("<<a", n) + "\n",
		"bitor":     "x = a" + rep("|a", n) + "\n",
		"attr":      "x = a" + rep(".a", n) + "\n",
		"call":      "x = a" + rep("()", n) + "\n",
		"subscript": "x = a" + rep("[0]", n) + "\n",
		"compare":   "x = a" + rep("<a", n) + "\n",
		"or":        "x = a" + rep(" or a", n) + "\n",
		"and":       "x = a" + rep(" and a", n) + "\n",
		"union":     "x: a" + rep("|a", n) + "\n",
		"annattr":   "x: a" + rep(".a", n) + "\n",
		"allplus":   "__all__ = []" + rep("+[]", n) + "\n",
		"default":   "def f(x=a" + rep("+a", n) + "): pass\n",
		"base":      "class C(a" + rep(".a", n) + "): pass\n",
		"decorator": "@a" + rep(".a", n) + "\ndef f(): pass\n",
		"return":    "def f() -> a" + rep("|a", n) + ": pass\n",
	}
}

// A chain of hundreds of thousands of links is far past what any walker could take on the stack,
// and no real expression comes near it. Every shape ends in an error, and the module
// is still extracted.
func TestHostileChainsDoNotOverflowTheStack(t *testing.T) {
	for name, src := range chainSources(300_000) {
		t.Run(name, func(t *testing.T) {
			src += "def after(): pass\n"
			runBounded(t, src, 20*time.Second, 100)
		})
	}
}

// The tail of a hostile chain is dropped, but what follows it in the file is not.
func TestHostileChainKeepsTheRestOfTheFile(t *testing.T) {
	src := chainSources(100_000)["binop"] + "def after(): pass\n"
	mod, errs := ExtractModule("m", []byte(src))
	if len(errs) == 0 {
		t.Error("want a parse error for the chain, got none")
	}
	if len(mod.Functions) != 1 || mod.Functions[0].Name != "after" {
		t.Errorf("got functions %v, want after", mod.Functions)
	}
}

// An elif ladder is not capped, so every walker of the module has to follow it with
// a loop. Hundreds of thousands of branches fit in a few megabytes.
func TestLongElifLadderDoesNotOverflowTheStack(t *testing.T) {
	const n = 100_000
	rep := strings.Repeat
	for name, src := range map[string]string{
		"module": "if a:\n    pass\n" + rep("elif a:\n    pass\n", n) + "else:\n    def f(): pass\n",
		"class":  "class C:\n    if a:\n        pass\n" + rep("    elif a:\n        pass\n", n) + "    else:\n        x = 1\n",
		"all":    "if a:\n    pass\n" + rep("elif a:\n    pass\n", n) + "else:\n    __all__ = ['f']\ndef f(): pass\n",
	} {
		t.Run(name, func(t *testing.T) {
			runBounded(t, src, 20*time.Second, 400)
		})
	}
	mod, errs := ExtractModule("m", []byte("if a:\n    pass\n"+rep("elif a:\n    pass\n", n)+"else:\n    def f(): pass\n"))
	if len(errs) != 0 {
		t.Fatalf("got parse errors %v", errs)
	}
	if len(mod.Functions) != 1 || mod.Functions[0].Name != "f" {
		t.Errorf("got functions %v, want f from the last else", mod.Functions)
	}
}

// What the chain caps leave alone must still read the same: the longest chain a
// real file has is far below the cap.
func TestChainBelowTheCapIsKept(t *testing.T) {
	var b strings.Builder
	fmt.Fprintf(&b, "x = a%s\n", strings.Repeat("+a", maxChainForTest-1))
	mod, errs := ExtractModule("m", []byte(b.String()))
	if len(errs) != 0 {
		t.Fatalf("got parse errors %v", errs)
	}
	if len(mod.Attributes) != 1 || mod.Attributes[0].Value != "a"+strings.Repeat(" + a", maxChainForTest-1) {
		t.Errorf("chain not kept whole: %.60q", mod.Attributes[0].Value)
	}
}

// maxChainForTest is a little under the parser's cap on chain links, which is not
// exported: the test reads what a chain of that many links must come to.
const maxChainForTest = 900

// resolve extracts a package of generated files and returns what extractPackage does,
// with the time it took.
func resolve(t *testing.T, files map[string][]byte) (pkg *model.Package, err error, elapsed time.Duration) {
	t.Helper()
	start := time.Now()
	pkg, err = extractPackage(context.Background(), "pkg", files, []string{"pkg"}, func(*model.Module) {})
	return pkg, err, time.Since(start)
}

// A thousand modules that all re-export the same thousand names would publish a
// million aliases from a few kilobytes of source. The package is refused as too
// large, which the API reports as such, not as a failure to retry.
func TestAliasFanOutIsRefusedAsTooLarge(t *testing.T) {
	var big strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&big, "def f%d(): ...\n", i)
	}
	files := map[string][]byte{"pkg/__init__.py": nil, "pkg/_big.py": []byte(big.String())}
	for i := range 1000 {
		files[fmt.Sprintf("pkg/p%d.py", i)] = []byte("from ._big import *\n")
	}
	_, err, elapsed := resolve(t, files)
	if !errors.Is(err, wheel.ErrTooLarge) {
		t.Errorf("err = %v, want wheel.ErrTooLarge", err)
	}
	if elapsed > 10*time.Second*racebuild.Slowdown {
		t.Errorf("took %v", elapsed)
	}
}

// A chain of private star imports that public modules read. Every module of the chain
// binds the names of all the modules below it, so the work grows with the square of
// the chain's length, and no real package has a chain of thousands. It is refused after
// a bounded number of steps, not after minutes of work with the deadline long past.
func TestStarImportChainIsRefusedAsTooLarge(t *testing.T) {
	const chain, readers = 4000, 20
	files := map[string][]byte{"pkg/__init__.py": []byte("from ._m0 import *\n")}
	for i := range chain {
		files[fmt.Sprintf("pkg/_m%d.py", i)] = []byte(fmt.Sprintf("from ._m%d import *\nx%d = 1\n", i+1, i))
	}
	for i := range readers {
		files[fmt.Sprintf("pkg/p%d.py", i)] = []byte("from ._m0 import *\n")
	}
	_, err, elapsed := resolve(t, files)
	if !errors.Is(err, wheel.ErrTooLarge) {
		t.Errorf("err = %v, want wheel.ErrTooLarge", err)
	}
	if elapsed > 10*time.Second*racebuild.Slowdown {
		t.Errorf("took %v", elapsed)
	}
}

// A chain of the length that real code has resolves in full. Past maxImportDepth hops
// a re-export is not followed, with or without the limits on the resolver's work.
func TestShortStarImportChainResolves(t *testing.T) {
	const chain = 10
	files := map[string][]byte{"pkg/__init__.py": []byte("from ._m0 import *\n")}
	for i := range chain {
		files[fmt.Sprintf("pkg/_m%d.py", i)] = []byte(fmt.Sprintf("from ._m%d import *\ndef f%d(): ...\n", i+1, i))
	}
	files[fmt.Sprintf("pkg/_m%d.py", chain)] = []byte("def last(): ...\n")
	pkg, err, _ := resolve(t, files)
	if err != nil {
		t.Fatal(err)
	}
	var root *model.Module
	for _, m := range pkg.Modules {
		if m.Name == "pkg" {
			root = m
		}
	}
	if root == nil || len(root.Functions)+len(root.Aliases) != chain+1 {
		t.Errorf("pkg exports %v, want the %d functions of the chain and last", root, chain)
	}
}

// The resolver gives up when its context ends, wherever it stands.
func TestResolverStopsWhenContextEnds(t *testing.T) {
	var big strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&big, "def f%d(): ...\n", i)
	}
	files := map[string][]byte{"pkg/__init__.py": nil, "pkg/_big.py": []byte(big.String())}
	for i := range 200 {
		files[fmt.Sprintf("pkg/p%d.py", i)] = []byte("from ._big import *\n")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := extractPackage(ctx, "pkg", files, []string{"pkg"}, func(*model.Module) {}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// quadraticSources are shapes that cost time in proportion to the square of a count
// in the file: each accessor looked its attribute up by a scan of the class, and each
// constructor parameter looked its docstring entry up by a scan of the docstring.
// Sixty thousand accessors took 79 s.
func quadraticSources(n int) map[string]string {
	var accessors, args, params, fields strings.Builder
	accessors.WriteString("class C:\n")
	args.WriteString("class C:\n    \"\"\"Doc.\n\n    Args:\n")
	params.WriteString("    def __init__(self")
	fields.WriteString("from dataclasses import dataclass\n@dataclass\nclass D:\n    \"\"\"Doc.\n\n    Args:\n")
	var body strings.Builder
	for i := range n {
		fmt.Fprintf(&accessors, "    @a%d.setter\n    def b%d(self, v): pass\n", i, i)
		fmt.Fprintf(&args, "        a%d: doc\n", i)
		fmt.Fprintf(&params, ", a%d", i)
		fmt.Fprintf(&fields, "        a%d: doc\n", i)
		fmt.Fprintf(&body, "    a%d: int = 0\n", i)
	}
	args.WriteString("    \"\"\"\n" + params.String() + "): pass\n")
	fields.WriteString("    \"\"\"\n" + body.String())
	return map[string]string{
		"accessors":          accessors.String(),
		"constructor params": args.String(),
		"dataclass fields":   fields.String(),
	}
}

func TestHostileCountsStayLinear(t *testing.T) {
	for name, src := range quadraticSources(30_000) {
		t.Run(name, func(t *testing.T) { runBounded(t, src, 6*time.Second, 400) })
	}
}

// Thirty thousand top-level packages were each matched against every file, twice.
func TestManyTopLevelPackagesAreCollectedInOnePass(t *testing.T) {
	const n = 30_000
	files := make(map[string][]byte, n)
	names := make([]string, 0, n)
	for i := range n {
		files[fmt.Sprintf("p%d/__init__.py", i)] = []byte("x = 1\n")
		names = append(names, fmt.Sprintf("p%d", i))
	}
	start := time.Now()
	pkg := ExtractPackage(context.Background(), "p", files, names)
	if elapsed := time.Since(start); elapsed > 6*time.Second*racebuild.Slowdown {
		t.Errorf("took %v for %d packages, want at most %v", elapsed, n, 6*time.Second*racebuild.Slowdown)
	}
	if len(pkg.Modules) != n {
		t.Errorf("extracted %d modules, want %d", len(pkg.Modules), n)
	}
}

// Memory follows nodes, not bytes: a megabyte of "1," held seventy times its size, and
// the parser kept every node. The parser stops at its budget, and what it parsed
// before stays.
func TestParseStopsAtTheNodeBudget(t *testing.T) {
	src := "def first(): pass\n" + strings.Repeat("a\n", 600_000)
	var mod *model.Module
	var errs []error
	// A statement of one name is two nodes, so 600,000 lines pass 1,000,000.
	bounded(t, len(src), 10*time.Second, 200, func() { mod, errs = ExtractModule("m", []byte(src)) })
	if len(errs) == 0 || !strings.Contains(errs[0].Error(), "file too complex") {
		t.Errorf("errors = %v, want file too complex first", errs)
	}
	if len(mod.Functions) != 1 || mod.Functions[0].Name != "first" {
		t.Errorf("functions = %v, want first, which comes before the budget ends", mod.Functions)
	}
}

// A data table does not cost a node per number: past 20,000 elements the rest of the
// list stays as source text, and the value reads as it was written.
func TestDenseLiteralKeepsItsText(t *testing.T) {
	const n = 300_000
	list := "[" + strings.TrimSuffix(strings.Repeat("1, ", n), ", ") + "]"
	src := "x = " + list + "\ny = 1\n"
	var mod *model.Module
	var errs []error
	// Modelled, each element would hold about 70 bytes: 60 MiB for this list.
	bounded(t, len(src), 5*time.Second, 20, func() { mod, errs = ExtractModule("m", []byte(src)) })
	if len(errs) != 0 {
		t.Fatalf("errors = %v", errs)
	}
	if len(mod.Attributes) != 2 || mod.Attributes[0].Value != list {
		t.Errorf("x holds %d bytes, want the %d bytes of the list as written, and y after it", len(mod.Attributes[0].Value), len(list))
	}
}

// A list too long to model leaves __all__ unreadable, so it is dynamic: nothing is
// filtered out by a name list that was cut short.
func TestDenseAllIsDynamic(t *testing.T) {
	names := make([]string, 30_000)
	for i := range names {
		names[i] = fmt.Sprintf("'n%d'", i)
	}
	mod, _ := ExtractModule("m", []byte("__all__ = ["+strings.Join(names, ", ")+"]\n"))
	if mod.Exports == nil || !mod.Exports.Dynamic {
		t.Errorf("Exports = %+v, want dynamic", mod.Exports)
	}
}

func TestParseStopsWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := strings.Repeat("a\n", 500_000)
	var mod *model.Module
	var errs []error
	start := time.Now()
	mod, errs = ExtractModuleContext(ctx, "m", []byte(src))
	took := time.Since(start)
	if len(errs) == 0 {
		t.Errorf("no errors, want the reason the parse ended")
	}
	if mod != nil && len(mod.Functions)+len(mod.Classes)+len(mod.Attributes) != 0 {
		t.Errorf("module has members, want none from a parse that did not start")
	}
	if took > 2*time.Second {
		t.Errorf("took %v, want the parse to stop at once", took)
	}
}
