package ecosystem

import "testing"

// Module names from the 60-package corpus that goopy leaves out as test code,
// and public ones that a looser rule would hide from the missing-module check.
func TestIsTestModuleName(t *testing.T) {
	// joblib 1.5.3 keeps test_*.py files in joblib/test, so goopy leaves out
	// everything in that directory; django has a "test" package without any.
	mods := map[string]griffeModule{
		"joblib.test.test_memory": {},
		"joblib.test.common":      {},
		"django.test.client":      {},
	}
	testDirs := testPackages(mods)
	if !testDirs["joblib.test"] || testDirs["django.test"] || len(testDirs) != 1 {
		t.Fatalf("testPackages = %v, want only joblib.test", testDirs)
	}

	tests := map[string]bool{
		"jinja2.tests":                         true,
		"colorama.tests.ansitowin32_test":      true,
		"jsonschema.tests.test_validators":     true,
		"joblib.test.test_memory":              true,
		"joblib.test.common":                   true,
		"joblib.test.data.create_numpy_pickle": true,
		"sqlalchemy.testing.suite.test_select": true,
		"pkg.conftest":                         true,
		"werkzeug.test":                        false,
		"django.test.client":                   false,
		"numpy.testing":                        false,
		"sqlalchemy.testing":                   false,
		"sqlalchemy.testing.fixtures":          false,
		"pytest":                               false,
		"tests":                                false, // a top-level name is never a test marker
		"attrs.validators":                     false,
	}
	for name, want := range tests {
		if got := isTestModuleName(name, testDirs); got != want {
			t.Errorf("isTestModuleName(%q) = %v, want %v", name, got, want)
		}
	}
}
