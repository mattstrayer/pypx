package wheel

import (
	"maps"
	"testing"
)

func TestIsTestModule(t *testing.T) {
	cases := map[string]bool{
		"pandas/tests/plotting/frame/test_frame.py": true,
		"numpy/ma/tests/test_core.py":               true,
		"pkg/tests/__init__.py":                     true,
		"pkg/test/test_a.py":                        true,
		"pkg/test/helpers.py":                       true,
		"pkg/test/sub/deep.py":                      true,
		"pkg/test_utils.py":                         true,
		"pkg/utils_test.py":                         true,
		"pkg/conftest.py":                           true,
		"pkg/sub/conftest.py":                       true,
		"pkg/tests.py":                              true,
		"pytest/__init__.py":                        false,
		"pytest/main.py":                            false,
		"testing/__init__.py":                       false,
		"numpy/testing/__init__.py":                 false,
		"pkg/testing/utils.py":                      false,
		"pkg/core.py":                               false,
		"pkg/contest.py":                            false,
		"pkg/attest.py":                             false,
		"test/__init__.py":                          false,
		"django/test/__init__.py":                   false,
		"django/test/client.py":                     false,
		"werkzeug/test.py":                          false,
	}
	files := map[string]bool{"pkg/test/test_a.py": true}
	for path := range cases {
		files[path] = true
	}
	// django/test has no test files, so it must stay public.
	for _, p := range []string{"django/test/__init__.py", "django/test/client.py"} {
		files[p] = true
	}
	testDirs := TestDirs(maps.Keys(files))
	for path, want := range cases {
		if got := IsTestModule(path, testDirs); got != want {
			t.Errorf("IsTestModule(%q) = %v, want %v", path, got, want)
		}
	}
}
