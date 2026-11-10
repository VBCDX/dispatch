package main

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestHelpListsExactlyTheExitCodesTheBinaryUses keeps the root help's
// "exit codes:" block in step with the code: every os.Exit(N) and every
// exitName = N constant in this package's non-test sources must be listed,
// and every listed code must be one of them (0 is the normal return from
// main, so it's always listed).
func TestHelpListsExactlyTheExitCodesTheBinaryUses(t *testing.T) {
	_, block, ok := strings.Cut(usage, "\nexit codes:\n")
	if !ok {
		t.Fatal(`the root help has no "exit codes:" block`)
	}
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^  (\d+)  \S`).FindAllStringSubmatch(block, -1) {
		listed[m[1]] = true
	}

	used := map[string]bool{"0": true}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	exit := regexp.MustCompile(`os\.Exit\((\d+)\)|\bexit[A-Z]\w*\s*=\s*(\d+)`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range exit.FindAllStringSubmatch(string(src), -1) {
			used[m[1]+m[2]] = true
		}
	}
	if got, want := keys(listed), keys(used); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("help lists exit codes %v, the code uses %v", got, want)
	}
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
