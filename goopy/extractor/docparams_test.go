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
