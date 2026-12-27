package handler

import "testing"

// Source: pypx audit. Module constants documented with a string after the
// assignment, as rich and click do, had no description on the docs page.
func TestModuleConstantDescription(t *testing.T) {
	mod := extractModule(t, `DEFAULT_TIMEOUT = 5.0
"""Seconds to wait before giving up."""

MAX_RETRIES = 3
`, "")
	byName := map[string]DocConstant{}
	for _, c := range moduleConstants(mod) {
		byName[c.Name] = c
	}
	if got := byName["DEFAULT_TIMEOUT"].Description; got != "Seconds to wait before giving up." {
		t.Errorf("DEFAULT_TIMEOUT description = %q", got)
	}
	if got, ok := byName["MAX_RETRIES"]; !ok || got.Description != "" {
		t.Errorf("MAX_RETRIES = %+v (found %v), want no description", got, ok)
	}
}
