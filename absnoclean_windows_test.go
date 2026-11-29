package main

import (
	"os"
	"path/filepath"
	"testing"
)

// S22 (round 3): Windows paths that are rooted or drive-relative resolve
// like filepath.Abs, not by joining them to the working directory.
func TestAbsNoCleanWindows(t *testing.T) {
	wd, _ := os.Getwd()
	vol := filepath.VolumeName(wd)
	for _, p := range []string{`\work`, vol + `work`, `rel\dir`} {
		want, _ := filepath.Abs(p)
		if got := absNoClean(p); got != want {
			t.Errorf("absNoClean(%q) = %q, want %q", p, got, want)
		}
	}
}
