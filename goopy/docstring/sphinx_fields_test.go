package docstring

import "testing"

func TestSphinxParameterFieldAliases(t *testing.T) {
	for _, field := range []string{"keyword", "kwarg", "key", "arg", "argument", "parameter"} {
		t.Run(field, func(t *testing.T) {
			doc := Parse("Get a response.\n\n:" + field + " timeout: Timeout in seconds.")
			if len(doc.Params) != 1 || doc.Params[0].Name != "timeout" || doc.Params[0].Description != "Timeout in seconds." {
				t.Fatalf("%s: params %#v", field, doc.Params)
			}
		})
	}
}
