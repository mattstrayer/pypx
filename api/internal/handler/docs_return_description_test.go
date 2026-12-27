package handler

import "testing"

func TestReturnDescriptionWithoutType(t *testing.T) {
	// PYPX audit: a return description must survive without a type annotation.
	mod := extractModule(t, `def g_ret_notype(x):
    """Add one.

    Returns:
        The number plus one.
    """
    return x + 1
`, "")
	sym := convertFunction(mod.Functions[0], nil)
	if sym.Returns == nil || sym.Returns.Description != "The number plus one." || sym.Returns.Type != "" {
		t.Fatalf("returns = %#v, want description without type", sym.Returns)
	}
	if sym.Signature != "def g_ret_notype(x)" {
		t.Errorf("signature = %q", sym.Signature)
	}
}
