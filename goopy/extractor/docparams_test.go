package extractor

import (
	"testing"

	"github.com/pypx/goopy/model"
)

func TestVariadicAndSphinxParameterDocs(t *testing.T) {
	src := `def get(timeout=None, *args, **kwargs):
    r"""Get a response.

    :keyword timeout: Timeout in seconds.
    :param \*args: Positional arguments.
    :param \*\*kwargs: Optional arguments that request takes.
    """
    pass
`
	fn := extract(src).Functions[0]
	expected := map[string]struct {
		kind        model.ParamKind
		description string
	}{
		"timeout": {model.ParamPositionalOrKeyword, "Timeout in seconds."},
		"args":    {model.ParamVarPositional, "Positional arguments."},
		"kwargs":  {model.ParamVarKeyword, "Optional arguments that request takes."},
	}
	for _, p := range fn.Parameters {
		want := expected[p.Name]
		if p.Kind != want.kind || p.DocParam == nil || p.DocParam.Description != want.description {
			t.Errorf("%s: kind %s, doc %#v; want %s, %q", p.Name, p.Kind, p.DocParam, want.kind, want.description)
		}
	}
}

// joblib 1.5.3 joblib.func_inspect.filter_args documents "*args" and
// "**kwargs" for the plain parameters args=() and kwargs=dict(); griffe
// attaches those descriptions by name, and so must goopy.
func TestStarredDocsAttachToPlainParameters(t *testing.T) {
	src := `def filter_args(func, ignore_lst, args=(), kwargs=dict()):
    """Filters the given args and kwargs.

    Parameters
    ----------
    func: callable
        Function giving the argument specification
    *args: list
        Positional arguments passed to the function.
    **kwargs: dict
        Keyword arguments passed to the function
    """
    pass
`
	fn := extract(src).Functions[0]
	expected := map[string]string{
		"func":   "Function giving the argument specification",
		"args":   "Positional arguments passed to the function.",
		"kwargs": "Keyword arguments passed to the function",
	}
	for _, p := range fn.Parameters {
		want := expected[p.Name]
		got := ""
		if p.DocParam != nil {
			got = p.DocParam.Description
		}
		if got != want {
			t.Errorf("%s: description %q; want %q", p.Name, got, want)
		}
	}
}
