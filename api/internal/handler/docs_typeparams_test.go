package handler

import "testing"

// Source: numpy 2.5 stubs, which declare "def take[ScalarT: np.generic](...)".
// Before, the signature showed ScalarT with no declaration.
func TestSignatureShowsTypeParameters(t *testing.T) {
	mod := extractModule(t, `class Base: ...

def take[ScalarT: np.generic](a: ScalarT) -> ScalarT: ...

class Box[T: (int, str), *Ts, **P, V = int](Base): ...
`, "")
	if got, want := convertFunction(mod.Functions[0], nil).Signature, "def take[ScalarT: np.generic](a: ScalarT) -> ScalarT"; got != want {
		t.Errorf("function signature = %q, want %q", got, want)
	}
	var box *DocSymbol
	for _, cls := range mod.Classes {
		if cls.Name == "Box" {
			s := convertClass(cls, stubIndex{}, "m")
			box = &s
		}
	}
	if box == nil {
		t.Fatal("Box not extracted")
	}
	if want := "class Box[T: (int, str), *Ts, **P, V = int](Base)"; box.Signature != want {
		t.Errorf("class signature = %q, want %q", box.Signature, want)
	}
}

func TestOverloadSignatureShowsTypeParameters(t *testing.T) {
	mod := extractModule(t, `from typing import overload

@overload
def pick[T](a: list[T]) -> T: ...
@overload
def pick(a: str) -> str: ...
def pick(a): return a
`, "")
	got := overloadSignatures(mod.Functions[0], nil)
	want := []string{"def pick[T](a: list[T]) -> T", "def pick(a: str) -> str"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("overloads = %q, want %q", got, want)
	}
}
