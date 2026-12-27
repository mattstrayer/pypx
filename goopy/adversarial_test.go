package goopy

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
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

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	ExtractModule("m", []byte(src))
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)

	if elapsed > maxDuration {
		t.Errorf("took %v for %d bytes, want at most %v", elapsed, len(src), maxDuration)
	}
	allocated := int(after.TotalAlloc - before.TotalAlloc)
	if limit := maxAllocPerByte*len(src) + 8<<20; allocated > limit {
		t.Errorf("allocated %d bytes for %d bytes of source, want at most %d", allocated, len(src), limit)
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
