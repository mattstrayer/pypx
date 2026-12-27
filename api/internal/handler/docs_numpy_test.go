package handler

import "testing"

// Source: numpy 2.5 numpy.transpose. pypx.app served 491 numpy signatures that
// ended "-> p : ndarray" and left "x1, x2" parameters without a description.
func TestNumpyDocstringSignature(t *testing.T) {
	mod := extractModule(t, `def transpose(a, axes=None):
    """Reverse or permute the axes of an array.

    Parameters
    ----------
    a, b : array_like
        Input arrays.
    axes : tuple or list of ints, optional
        The permutation.

    Returns
    -------
    p : ndarray
        The array with its axes permuted.
    """
    return a
`, "")
	sym := convertFunction(mod.Functions[0], nil)
	if want := "def transpose(a: array_like, axes: tuple or list of ints = None) -> ndarray"; sym.Signature != want {
		t.Errorf("signature = %q, want %q", sym.Signature, want)
	}
	if sym.Returns == nil || sym.Returns.Type != "ndarray" || sym.Returns.Description != "The array with its axes permuted." {
		t.Errorf("returns = %#v", sym.Returns)
	}
	if sym.Parameters[0].Description != "Input arrays." {
		t.Errorf("a description = %q", sym.Parameters[0].Description)
	}
}
