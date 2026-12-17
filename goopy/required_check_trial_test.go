package goopy

import "testing"

func TestRequiredCheckTrial(t *testing.T) {
	t.Fatal("fails on purpose: a goopy failure must block a merge to main")
}
