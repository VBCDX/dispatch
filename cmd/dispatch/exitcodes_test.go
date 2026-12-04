package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestHelpListsExactlyTheExitCodesTheBinaryUses closes the exit-code contract
// in all three places a code can come from:
//
//   - every exit const in the package is documented: the consts are read out of
//     the source, not from exitCodeDocs, so adding one without a help entry
//     fails here;
//   - every literal os.Exit(N) is documented too: a code written straight into
//     os.Exit bypasses exitCode() and the table, and the text scan this
//     replaced caught exactly that;
//   - every documented code is reachable: each entry has a trigger, and the
//     built binary exits with that code, so an entry no path returns fails
//     too.
//
// The rendered help is checked as well: its "exit codes:" block must list
// exactly the documented codes.
func TestHelpListsExactlyTheExitCodesTheBinaryUses(t *testing.T) {
	consts := exitConsts(t)
	documented := documentedExitConsts(t)
	if len(consts) == 0 {
		t.Fatal("found no exit consts; the scan is broken")
	}
	for _, name := range consts {
		if !containsString(documented, name) {
			t.Errorf("exit const %s is not in exitCodeDocs, so the help cannot list it; the block declaring exitSuccess/exitFailure/exitUsage holds exit codes only", name)
		}
	}
	for _, name := range documented {
		if !containsString(consts, name) {
			t.Errorf("exitCodeDocs names %s, which is not an exit const in this package", name)
		}
	}
	documentedCodes := map[int]bool{}
	for _, d := range exitCodeDocs {
		documentedCodes[d.code] = true
	}
	for code, path := range exitLiterals(t) {
		if !documentedCodes[code] {
			t.Errorf("os.Exit(%d) in %s returns an exit code the help does not document", code, path)
		}
	}

	_, block, ok := strings.Cut(usage, "\nexit codes:\n")
	if !ok {
		t.Fatal(`the root help has no "exit codes:" block`)
	}
	listed := map[int]bool{}
	for _, m := range regexp.MustCompile(`(?m)^  (\d+)  \S`).FindAllStringSubmatch(block, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("the help lists %q, which is not a number", m[1])
		}
		listed[n] = true
	}
	if len(listed) == 0 {
		t.Fatal("the help's exit codes block lists nothing")
	}
	for _, d := range exitCodeDocs {
		if !listed[d.code] {
			t.Errorf("the help does not list exit code %d", d.code)
		}
	}
	if len(listed) != len(exitCodeDocs) {
		t.Errorf("the help lists %d codes, the binary documents %d (listed %v)", len(listed), len(exitCodeDocs), listed)
	}

	// Behaviour: each documented code has a trigger, and the real binary exits
	// with that code. A new code without a trigger fails here rather than being
	// documented on trust.
	triggers := map[int][]string{
		exitSuccess: {"--help"},
		exitFailure: {"check", "--env-file", "/nonexistent"},
		exitUsage:   {"bogus"},
	}
	h := newBinaryHarness(t)
	for _, d := range exitCodeDocs {
		args, ok := triggers[d.code]
		if !ok {
			t.Fatalf("exit code %d has no trigger here: add one that ends in it", d.code)
		}
		if got := h.run(args...); got.rc != d.code {
			t.Errorf("dispatch %s: rc %d, want the documented %d", strings.Join(args, " "), got.rc, d.code)
		}
	}
}

// exitConsts returns the name of every exit-code const in the package, sorted.
// It reads the non-test source: the const block that declares exitSuccess,
// exitFailure or exitUsage (by convention that block holds exit codes only,
// see cli.go), plus any const named exit-something, so a code declared in a
// block of its own is found too.
func exitConsts(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			names := constNames(gd)
			if names["exitSuccess"] || names["exitFailure"] || names["exitUsage"] {
				for name := range names {
					seen[name] = true
				}
				continue
			}
			for name := range names {
				if exitConstName.MatchString(name) {
					seen[name] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// exitLiterals returns the integer arguments passed to os.Exit in the
// package's non-test files, with the file that passes them. A literal code
// bypasses exitCode()'s consts and the table, so each one has to be
// documented: the text scan this test replaced caught those with a regex.
func exitLiterals(t *testing.T) map[int]string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	out := map[int]string{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Exit" || len(call.Args) != 1 {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "os" {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.INT {
				return true
			}
			code, err := strconv.Atoi(lit.Value)
			if err != nil {
				t.Fatalf("%s: os.Exit(%s): %v", path, lit.Value, err)
			}
			out[code] = path
			return true
		})
	}
	return out
}

// documentedExitConsts returns the const names exitCodeDocs uses as its codes,
// sorted. Each entry must be a composite literal whose first element is an
// identifier: a bare number would leave the code unnamed and is refused.
func documentedExitConsts(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "cli.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for _, name := range vs.Names {
			if name.Name != "exitCodeDocs" {
				continue
			}
			for _, v := range vs.Values {
				cl, ok := v.(*ast.CompositeLit)
				if !ok {
					continue
				}
				for i, elt := range cl.Elts {
					entry, ok := elt.(*ast.CompositeLit)
					if !ok || len(entry.Elts) == 0 {
						t.Errorf("exitCodeDocs entry %d is not a {code, doc} literal", i)
						continue
					}
					id, ok := entry.Elts[0].(*ast.Ident)
					if !ok {
						t.Errorf("exitCodeDocs entry %d does not name an exit const", i)
						continue
					}
					out = append(out, id.Name)
				}
			}
		}
		return true
	})
	sort.Strings(out)
	return out
}

func constNames(gd *ast.GenDecl) map[string]bool {
	names := map[string]bool{}
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, name := range vs.Names {
			names[name.Name] = true
		}
	}
	return names
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// exitConstName matches a const that names an exit code, e.g. exitConfig.
var exitConstName = regexp.MustCompile(`^exit[A-Z]`)
