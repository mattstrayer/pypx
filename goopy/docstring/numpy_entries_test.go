package docstring

import (
	"reflect"
	"testing"

	"github.com/pypx/goopy/model"
)

// Source: numpy 2.5 numpy.transpose. The live docs showed its signature as
// "-> p : ndarray" because the whole Returns header became the type.
func TestParseNumPyNamedReturn(t *testing.T) {
	doc := parseNumPy(`Reverse or permute the axes of an array; returns the modified array.

Parameters
----------
a : array_like
    Input array.
axes : tuple or list of ints, optional
    If specified, it must be a tuple or list which contains a permutation.

Returns
-------
p : ndarray
    ` + "`" + `a` + "`" + ` with its axes permuted.  A view is returned whenever possible.
`)
	want := &model.DocReturn{Name: "p", Type: "ndarray", Description: "`a` with its axes permuted.  A view is returned whenever possible."}
	if !reflect.DeepEqual(doc.Returns, want) {
		t.Errorf("Returns = %+v, want %+v", doc.Returns, want)
	}
	if got := doc.Params[1]; got.Name != "axes" || got.Type != "tuple or list of ints" {
		t.Errorf("axes = %+v, want type %q without \", optional\"", got, "tuple or list of ints")
	}
}

// Source: numpy 2.5 numpy.unique, which returns up to four documented values.
func TestParseNumPyMultipleReturns(t *testing.T) {
	doc := parseNumPy(`Find the unique elements of an array.

Returns
-------
unique : ndarray
    The sorted unique values.
unique_indices : ndarray, optional
    The indices of the first occurrences of the unique values in the
    original array. Only provided if ` + "`" + `return_index` + "`" + ` is True.
unique_counts : ndarray, optional
    The number of times each of the unique values comes up in the
    original array.
`)
	if doc.Returns == nil || doc.Returns.Type != "" {
		t.Fatalf("Returns = %+v, want no single type for several entries", doc.Returns)
	}
	want := "unique (ndarray): The sorted unique values. " +
		"unique_indices (ndarray): The indices of the first occurrences of the unique values in the original array. Only provided if `return_index` is True. " +
		"unique_counts (ndarray): The number of times each of the unique values comes up in the original array."
	if doc.Returns.Description != want {
		t.Errorf("Description = %q, want %q", doc.Returns.Description, want)
	}
}

func TestParseNumPyUnnamedReturnKeepsType(t *testing.T) {
	doc := parseNumPy("Add.\n\nReturns\n-------\nndarray or scalar\n    The sum.\n")
	want := &model.DocReturn{Type: "ndarray or scalar", Description: "The sum."}
	if !reflect.DeepEqual(doc.Returns, want) {
		t.Errorf("Returns = %+v, want %+v", doc.Returns, want)
	}
}

func TestParseNumPyYieldsNamedEntry(t *testing.T) {
	doc := parseNumPy("Iterate.\n\nYields\n------\nitem : int\n    The next item.\n")
	want := &model.DocReturn{Name: "item", Type: "int", Description: "The next item."}
	if !reflect.DeepEqual(doc.Yields, want) {
		t.Errorf("Yields = %+v, want %+v", doc.Yields, want)
	}
}

// Source: numpy 2.5 numpy.add documents both inputs in one entry.
func TestParseNumPySplitsCommaNamedParams(t *testing.T) {
	doc := parseNumPy(`Add arguments element-wise.

Parameters
----------
x1, x2 : array_like
    The arrays to be added.
    If ` + "`" + `` + "`" + `x1.shape != x2.shape` + "`" + `` + "`" + `, they must be broadcastable to a common shape.
out : ndarray, None, or tuple of ndarray and None, optional
    A location into which the result is stored.
`)
	want := []*model.DocParam{
		{Name: "x1", Type: "array_like", Description: "The arrays to be added. If ``x1.shape != x2.shape``, they must be broadcastable to a common shape."},
		{Name: "x2", Type: "array_like", Description: "The arrays to be added. If ``x1.shape != x2.shape``, they must be broadcastable to a common shape."},
		{Name: "out", Type: "ndarray, None, or tuple of ndarray and None", Description: "A location into which the result is stored."},
	}
	if !reflect.DeepEqual(doc.Params, want) {
		for _, p := range doc.Params {
			t.Logf("param %+v", p)
		}
		t.Errorf("Params = %d entries, want %d", len(doc.Params), len(want))
	}
}

// Source: the scipy convention of listing rarely used arguments after the main
// Parameters section.
func TestParseNumPyOtherParameters(t *testing.T) {
	doc := parseNumPy(`Fit a model.

Parameters
----------
x : array_like
    Data.

Other Parameters
----------------
tol : float, optional
    Tolerance.
**kwargs
    Passed to the solver.
`)
	if len(doc.Params) != 3 {
		t.Fatalf("Params = %+v, want x, tol and **kwargs", doc.Params)
	}
	if got := doc.Params[1]; got.Name != "tol" || got.Type != "float" || got.Description != "Tolerance." {
		t.Errorf("tol = %+v", got)
	}
	if got := doc.Params[2]; got.Name != "**kwargs" || got.Description != "Passed to the solver." {
		t.Errorf("kwargs = %+v", got)
	}
}

func TestParseNumPyParamsWithoutDescriptions(t *testing.T) {
	doc := parseNumPy("Run.\n\nParameters\n----------\nx : int\ny : str\n    Text.\n")
	if len(doc.Params) != 2 || doc.Params[0].Name != "x" || doc.Params[1].Name != "y" || doc.Params[1].Description != "Text." {
		t.Errorf("Params = %+v", doc.Params)
	}
}

// Source: joblib 1.5.3 joblib.numpy_pickle.dump and joblib.memory.expires_after,
// which write "name: type" with no space before the colon. Griffe reads these.
func TestParseNumPyHeaderWithoutSpaceBeforeColon(t *testing.T) {
	doc := parseNumPy(`Persist an arbitrary Python object into one file.

Parameters
----------
value: any Python object
    The object to store to disk.
days, seconds, weeks: numbers
    argument passed to a timedelta.
`)
	want := []*model.DocParam{
		{Name: "value", Type: "any Python object", Description: "The object to store to disk."},
		{Name: "days", Type: "numbers", Description: "argument passed to a timedelta."},
		{Name: "seconds", Type: "numbers", Description: "argument passed to a timedelta."},
		{Name: "weeks", Type: "numbers", Description: "argument passed to a timedelta."},
	}
	if !reflect.DeepEqual(doc.Params, want) {
		for _, p := range doc.Params {
			t.Logf("param %+v", p)
		}
		t.Errorf("Params = %d entries, want %d", len(doc.Params), len(want))
	}
}
