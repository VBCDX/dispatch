package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestEnvExampleListsEveryVariable: .env.example is what a fresh clone copies,
// so every variable the repository reads must be listed there. The readers are
// found where they are, not from a hand-kept list:
//
//   - the server's loader, by running it (loaderKeys: the keys it actually
//     asks for, so a read added to the loader is unlisted until it is
//     documented);
//   - the Go source, by parsing every file and reading the literal name in
//     os.Getenv / os.LookupEnv / os.Setenv and t.Setenv calls (the CLI's agent
//     token and URL, the store test helper's settings);
//   - web/vite.config.ts, by its process.env.NAME reads;
//   - docker-compose.yml, by the ${NAME...} references in its values.
//
// Each source names the file that reads it, so a failure says where to look.
func TestEnvExampleListsEveryVariable(t *testing.T) {
	example := envExample(t)
	readers := map[string]string{}
	for _, key := range loaderKeys() {
		readers[key] = "the config loader"
	}
	for name, path := range goEnvNames(t) {
		readers[name] = path
	}
	for _, name := range viteEnvNames(t) {
		readers[name] = "web/vite.config.ts"
	}
	for _, name := range composeEnvNames(t) {
		readers[name] = "docker-compose.yml"
	}
	if len(readers) < 20 {
		t.Fatalf("found only %d variables; the scan is broken: %v", len(readers), readers)
	}
	for name, where := range readers {
		if _, ok := example[name]; !ok {
			t.Errorf(".env.example does not list %s (read in %s)", name, where)
		}
	}
}

// goEnvNames returns the literal names passed to os.Getenv, os.LookupEnv,
// os.Setenv and t.Setenv anywhere in the repository's Go source, with the file
// that passes them.
func goEnvNames(t *testing.T) map[string]string {
	t.Helper()
	root := filepath.Join("..", "..")
	out := map[string]string{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", "mocks", ".git", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		isTest := strings.HasSuffix(path, "_test.go")
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			switch sel.Sel.Name {
			case "Getenv", "Setenv":
			case "LookupEnv":
				// A test's LookupEnv usually probes a fixture it asserts is
				// absent (an unknown key), not a setting to document; outside
				// tests it is a read like any other.
				if isTest {
					return true
				}
			default:
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			name, err := strconv.Unquote(lit.Value)
			if err != nil || !envName.MatchString(name) {
				return true
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				rel = path
			}
			out[name] = rel
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// viteEnvNames returns the process.env.NAME reads in web/vite.config.ts.
func viteEnvNames(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "web", "vite.config.ts"))
	if err != nil {
		t.Fatal(err)
	}
	return sortedNames(viteEnv.FindAllStringSubmatch(string(raw), -1))
}

// composeEnvNames returns the ${NAME...} references in docker-compose.yml.
// The document is parsed first, so a reference inside a value is found
// wherever it sits; only the scalar text is then searched.
func composeEnvNames(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("docker-compose.yml: %v", err)
	}
	var values []string
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			values = append(values, v)
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(doc)
	var names [][]string
	for _, v := range values {
		names = append(names, composeEnv.FindAllStringSubmatch(v, -1)...)
	}
	return sortedNames(names)
}

func sortedNames(matches [][]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range matches {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	sort.Strings(out)
	return out
}

var (
	envName    = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	viteEnv    = regexp.MustCompile(`process\.env\.([A-Z][A-Z0-9_]*)`)
	composeEnv = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*)`)
)
