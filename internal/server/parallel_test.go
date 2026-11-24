package server

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/VBCDX/dispatch/internal/auth"
	"github.com/VBCDX/dispatch/internal/store/storetest"
)

// The package's tests run in parallel: each builds its own harness (a store,
// an embedded NATS server and an httptest server), so they share nothing,
// and run one after another they take longer than the package timeout on a
// loaded runner. A test that has to run alone says why, in a doc comment
// line "// serial: <reason>".

// problems reports each top-level test of one file that neither starts with
// t.Parallel() nor carries a serial reason.
func problems(t *testing.T, fset *token.FileSet, name string, src any) []string {
	t.Helper()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	var out []string
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") || !takesT(fn) {
			continue
		}
		if serialReason(fn.Doc) {
			continue
		}
		if !startsParallel(fn) {
			out = append(out, fn.Name.Name)
		}
	}
	return out
}

// takesT is true for a func whose one parameter is a *testing.T (TestMain
// takes a *testing.M and is not a test).
func takesT(fn *ast.FuncDecl) bool {
	if fn.Type.Params.NumFields() != 1 {
		return false
	}
	star, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "T" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "testing"
}

func serialReason(doc *ast.CommentGroup) bool {
	if doc == nil {
		return false
	}
	for _, c := range doc.List {
		if r, ok := strings.CutPrefix(c.Text, "// serial:"); ok && strings.TrimSpace(r) != "" {
			return true
		}
	}
	return false
}

func startsParallel(fn *ast.FuncDecl) bool {
	if fn.Body == nil || len(fn.Body.List) == 0 || len(fn.Type.Params.List[0].Names) != 1 {
		return false
	}
	param := fn.Type.Params.List[0].Names[0].Name
	es, ok := fn.Body.List[0].(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := es.X.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Parallel" {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == param
}

func TestEveryTestRunsInParallelOrSaysWhyNot(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		for _, name := range problems(t, fset, f, nil) {
			t.Errorf("%s: %s neither starts with t.Parallel() nor says \"// serial: <reason>\"", f, name)
		}
	}
}

// The check itself, on each shape it has to tell apart.
func TestProblemsTellsTheShapesApart(t *testing.T) {
	t.Parallel()
	const head = "package p\nimport \"testing\"\n"
	cases := []struct {
		name, src string
		want      []string
	}{
		{"parallel", head + "func TestA(t *testing.T) { t.Parallel() }", nil},
		{"another param name", head + "func TestA(tt *testing.T) { tt.Parallel() }", nil},
		{"serial with a reason", head + "// serial: it times things.\nfunc TestA(t *testing.T) {}", nil},
		{"missing", head + "func TestA(t *testing.T) { _ = 1 }", []string{"TestA"}},
		{"empty", head + "func TestA(t *testing.T) {}", []string{"TestA"}},
		{"not first", head + "func TestA(t *testing.T) { _ = 1; t.Parallel() }", []string{"TestA"}},
		{"someone else's Parallel", head + "func TestA(t *testing.T) { u := t; u.Parallel() }", []string{"TestA"}},
		{"serial without a reason", head + "// serial:\nfunc TestA(t *testing.T) {}", []string{"TestA"}},
		{"not a test", head + "func helper(t *testing.T) {}\nfunc BenchmarkA(b *testing.B) {}\nfunc TestMain(m *testing.M) {}", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := problems(t, token.NewFileSet(), c.name+".go", c.src)
			if strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Errorf("problems = %v, want %v", got, c.want)
			}
		})
	}
}

// Parallel tests share no data: each storetest.Run builds its own database
// per backend (a SQLite file in the test's own temp dir, a Postgres schema
// of its own), and each harness seeds its own copy of the demo data. If two
// runs shared one, the second sign-up of the same address would be refused
// as a duplicate.
func TestParallelTestsShareNoDatabase(t *testing.T) {
	t.Parallel()
	var first []string
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		h.createUser("isolation@example.com", testPassword)
		first = append(first, b.URL)
	})
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		hash := auth.HashPassword(testPassword)
		if _, err := h.st.CreateLocalUser(context.Background(), "isolation@example.com", "Test User", hash); err != nil {
			t.Fatalf("the same address in a second run's database: %v (two runs share one database)", err)
		}
		for _, u := range first {
			if u == b.URL {
				t.Fatalf("two runs were given the same database URL")
			}
		}
	})
}
