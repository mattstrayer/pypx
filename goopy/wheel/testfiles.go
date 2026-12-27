package wheel

import (
	"iter"
	"strings"
)

// The rules below say which source files are test code. A wheel read skips them
// before it inflates them, and goopy leaves them out of a package, so both sides
// must agree.

// SourcePath returns the path a file has in the import tree, as a .py file:
// "foo-stubs/bar.pyi" is "foo/bar.py". Every rule for module names, test code and
// private modules reads this form, so it holds for stubs too.
func SourcePath(path string) string {
	if !strings.HasSuffix(path, ".pyi") {
		return path
	}
	path = strings.TrimSuffix(path, "i")
	if first, rest, ok := strings.Cut(path, "/"); ok {
		return strings.TrimSuffix(first, stubDirSuffix) + "/" + rest
	}
	return path
}

// TestDirs returns the directories that directly contain a test_*.py or
// *_test.py file, or a stub of that name. paths are the names of the archive's
// source files.
func TestDirs(paths iter.Seq[string]) map[string]bool {
	dirs := map[string]bool{}
	for path := range paths {
		path = SourcePath(path)
		i := strings.LastIndex(path, "/")
		if i < 0 {
			continue
		}
		base := path[i+1:]
		if strings.HasSuffix(base, ".py") && (strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py")) {
			dirs[path[:i]] = true
		}
	}
	return dirs
}

// IsTestModule returns true for test code: a "tests" directory, a "test"
// directory that holds test files (testDirs), or a file named test_*.py,
// *_test.py, conftest.py, or tests.py. The first segment (the top-level
// package) is exempt. "test.py" and "testing" stay public because they are
// documented API (werkzeug.test, numpy.testing).
func IsTestModule(path string, testDirs map[string]bool) bool {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if i == 0 {
			continue
		}
		if i < len(parts)-1 {
			if part == "tests" {
				return true
			}
			// "test" is public API in some packages (django.test), so it
			// counts as test code only when it directly holds test files.
			if part == "test" && testDirs[strings.Join(parts[:i+1], "/")] {
				return true
			}
			continue
		}
		switch {
		case part == "tests.py", part == "conftest.py",
			strings.HasPrefix(part, "test_") && strings.HasSuffix(part, ".py"),
			strings.HasSuffix(part, "_test.py"):
			return true
		}
	}
	return false
}
