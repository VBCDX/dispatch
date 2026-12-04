package main

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The arm table is docs/coverage-arms.tsv: every coverage block the merged
// profile reports with count 0 in a package on its scope line, classified
// reachable (a test covers it), dead-by-construction (no input reaches it) or
// crash-path (only a failure the test environment cannot inject). This test
// is the table's other half. It reads the tree, and when a merged profile is
// named in DISPATCH_COVER_ARMS_PROFILE it reads the measurement too, so the
// table cannot claim a covered arm whose test is gone and an uncovered arm
// cannot stay out of the table.

const (
	armReachable = "reachable"
	armDead      = "dead-by-construction"
	armCrash     = "crash-path"
)

type coverageArm struct {
	pkg   string
	file  string
	block string
	fn    string
	stmts int
	class string
	proof string
}

type coverageArms struct {
	scope []string
	rows  []coverageArm
}

type coverageArmBlock struct {
	stmts int
	count int
}

// TestCoverageArms checks docs/coverage-arms.tsv: the rows against the code,
// and, when one is named, the rows and the whole table against a merged
// coverage profile.
func TestCoverageArms(t *testing.T) {
	root := coverageArmsRoot(t)
	coverageArmsCIStep(t, root)
	table := readCoverageArms(t, filepath.Join(root, "docs", "coverage-arms.tsv"))

	scope := make(map[string]bool, len(table.scope))
	for _, pkg := range table.scope {
		scope[pkg] = true
	}

	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	tests := map[string]map[string]bool{}
	rows := map[string]bool{}
	for _, arm := range table.rows {
		span := coverageArmsSpan(t, arm.file+" "+arm.block, arm.block)
		where := arm.file + " " + span.String()
		if rows[where] {
			t.Fatalf("%s: two rows for one block", where)
		}
		rows[where] = true
		if !scope[arm.pkg] {
			t.Fatalf("%s: package %s is not on the scope line", where, arm.pkg)
		}
		if path.Dir(arm.file) != arm.pkg {
			t.Fatalf("%s: the file is in %s, the row says %s", where, path.Dir(arm.file), arm.pkg)
		}
		if span.endLine < span.startLine || (span.endLine == span.startLine && span.endCol <= span.startCol) {
			t.Fatalf("%s: the block ends before it starts", where)
		}
		coverageArmsEnd(t, root, where, arm.file, span)
		af := coverageArmsParse(t, fset, root, arm.file, files)
		if got := coverageArmsFunc(t, fset, af, where, span.startLine, span.startCol); got != arm.fn {
			t.Fatalf("%s: the block is in %q, the table says %q", where, got, arm.fn)
		}
		switch arm.class {
		case armReachable:
			if arm.proof == "" {
				t.Fatalf("%s: a reachable row names no test", where)
			}
			for _, ref := range strings.Split(arm.proof, ",") {
				pkg, name, ok := strings.Cut(ref, "::")
				if !ok || pkg == "" || name == "" {
					t.Fatalf("%s: proof %q is not <package>::<test>", where, ref)
				}
				if tests[pkg] == nil {
					tests[pkg] = coverageArmsTests(t, root, pkg)
				}
				if !tests[pkg][name] {
					t.Fatalf("%s: %s is not a test of %s", where, name, pkg)
				}
			}
		case armDead, armCrash:
			if arm.proof == "" || strings.Contains(arm.proof, "::") {
				t.Fatalf("%s: a %s row records an attempt and a reason, not a test", where, arm.class)
			}
		default:
			t.Fatalf("%s: unknown class %q", where, arm.class)
		}
	}

	profiles := os.Getenv("DISPATCH_COVER_ARMS_PROFILE")
	if profiles == "" {
		t.Log("no merged profile named: the table was checked against the tree, not the measurement")
		return
	}
	module := coverageArmsModule(t, root)
	blocks := map[string]*coverageArmBlock{}
	for _, name := range strings.Split(profiles, string(os.PathListSeparator)) {
		if name == "" {
			continue
		}
		// A relative profile is relative to the module root, not to the
		// package directory `go test` starts in, so the same value works from
		// a shell at the root and in the CI step that runs ./cmd/dispatch.
		if !filepath.IsAbs(name) {
			name = filepath.Join(root, filepath.FromSlash(name))
		}
		coverageArmsProfile(t, name, module, blocks)
	}
	if len(blocks) == 0 {
		t.Fatalf("the named profiles hold no block")
	}
	for _, arm := range table.rows {
		where := arm.file + " " + coverageArmsSpan(t, arm.file+" "+arm.block, arm.block).String()
		b, ok := blocks[where]
		if !ok {
			t.Fatalf("%s: the profile does not report the block", where)
		}
		if arm.stmts != b.stmts {
			t.Fatalf("%s: the table states %d statements, the profile reports %d", where, arm.stmts, b.stmts)
		}
		if arm.class == armReachable && b.count == 0 {
			t.Fatalf("%s: reachable, but the profile covers it 0 times", where)
		}
		if arm.class != armReachable && b.count != 0 {
			t.Fatalf("%s: %s, but the profile covers it %d times", where, arm.class, b.count)
		}
	}
	for where, b := range blocks {
		if b.stmts == 0 || b.count != 0 {
			continue
		}
		pkg := path.Dir(strings.SplitN(where, " ", 2)[0])
		if scope[pkg] && !rows[where] {
			t.Errorf("%s: uncovered, and the table has no row", where)
		}
	}
}

// TestCoverageArmsEndComment drives coverageArmsEnd with spans the toolchain
// printed, not ones written here: it builds a fixture package and reads the
// block positions out of the profile `go test -coverprofile` writes. The
// statements carry trailing comments, the shape the comment branch exists for,
// and the profile ends them one past the last code byte, at the first space
// before the comment. Every printed span must be accepted, and either neighbour
// of a comment-terminated span must be refused.
//
// The fixture also holds two shapes no profile ever prints, so that the columns
// they put on a line are refused against real source: a // inside a string
// literal, and a second marker inside a comment. Their columns are located in
// the fixture text, not read from the profile. Tokens that open on an earlier
// line, and so need a scan of the whole file, are TestCoverageArmsEndSpansLines.
func TestCoverageArmsEndComment(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatalf("the go command is not on PATH, so the fixture profile cannot be generated: %v", err)
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod": "module coverfixture\n\ngo 1.21\n",
		"fixture.go": "package coverfixture\n\n" +
			"func fail() {\n\tpanic(\"boom\") // unreachable\n}\n\n" +
			"func fail2() {\n\tpanic(\"boom2\") /* unreachable */\n}\n\n" +
			"func quoted() {\n\tpanic(\"a // b\")\n}\n\n" +
			"func abutting() {\n\tpanic(\"http://x\")\n}\n\n" +
			"func note() int {\n\tx := 1 // noted // later\n\tif x > 0 {\n\t\treturn x\n\t}\n\treturn 0\n}\n\n" +
			"func spin() {\n\tfor {\n\t\tcontinue // skip\n\t}\n}\n",
		"fixture_test.go": "package coverfixture\n\nimport \"testing\"\n\nfunc TestNothing(t *testing.T) {}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	profile := filepath.Join(dir, "cover.out")
	cmd := exec.Command("go", "test", "-count=1", "-covermode=atomic", "-coverprofile="+profile, ".")
	cmd.Dir = dir
	// Drop a caller's GOFLAGS and GOPROXY: the fixture is a module of its own
	// with no dependencies, so it must not inherit either.
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOFLAGS=") || strings.HasPrefix(kv, "GOPROXY=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "GOFLAGS=", "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test the fixture: %v\n%s", err, out)
	}
	fileSrc := coverageArmsRead(t, dir, "fixture.go")
	lines := fileSrc.lines
	raw, err := os.ReadFile(profile)
	if err != nil {
		t.Fatalf("read the fixture profile: %v", err)
	}
	want := []string{`panic("boom")`, `panic("boom2")`, `panic("a // b")`, "continue"}
	found := make(map[string]bool, len(want))
	seen := 0
	for _, row := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(row)
		if len(fields) != 3 || !strings.HasPrefix(fields[0], "coverfixture/fixture.go:") {
			continue
		}
		span := coverageArmsSpan(t, "fixture", strings.TrimPrefix(fields[0], "coverfixture/fixture.go:"))
		if span.endLine != span.startLine {
			continue
		}
		seen++
		text := lines[span.endLine-1]
		for _, w := range want {
			if strings.Contains(text, w) {
				found[w] = true
			}
		}
		// Every span the profile prints has to be accepted.
		coverageArmsEnd(t, dir, "fixture.go "+span.String(), "fixture.go", span)
		if span.endCol-1 >= len(text) || text[span.endCol-1] == '{' || text[span.endCol-1] == '}' {
			continue
		}
		rest := strings.TrimLeft(text[span.endCol-1:], " \t")
		if !(strings.HasPrefix(rest, "//") || strings.HasPrefix(rest, "/*")) {
			t.Fatalf("fixture.go:%d prints %s, which does not end before a comment", span.endLine, span.String())
		}
		// One column either side is inside the statement or inside the comment.
		for _, col := range []int{span.endCol - 1, span.endCol + 1} {
			if fileSrc.endOK(span.endLine, col) {
				t.Fatalf("fixture.go:%d: the guard accepted %d, one column off the printed %d", span.endLine, col, span.endCol)
			}
		}
	}
	for _, w := range want {
		if !found[w] {
			t.Fatalf("the fixture profile has no block for %q:\n%s", w, raw)
		}
	}
	if seen < len(want) {
		t.Fatalf("the fixture profile describes %d single-line blocks, want at least %d:\n%s", seen, len(want), raw)
	}
	// The columns no profile prints, located in the generated fixture and
	// refused: the space before a // inside a string literal, the space before
	// a second // inside a comment, and the // itself where code abuts it.
	for _, c := range []struct {
		stmt, marker string
		at           int // 0: the space before the marker, 1: the marker's first byte
	}{
		{`panic("a // b")`, `// b"`, 0},
		{"x := 1", "// later", 0},
		{`panic("http://x")`, "//x", 1},
	} {
		lineNo, text := 0, ""
		for i, line := range lines {
			if strings.Contains(line, c.stmt) {
				lineNo, text = i+1, line
			}
		}
		k := strings.Index(text, c.marker)
		if lineNo == 0 || k < 0 {
			t.Fatalf("the fixture has no %q line", c.stmt)
		}
		if col := k + c.at; fileSrc.endOK(lineNo, col) {
			t.Errorf("%s: the guard accepted column %d, inside a literal or a comment", strings.TrimSpace(text), col)
		}
	}
}

// TestCoverageArmsEndSpansLines proves the guard reads a token that opened on
// an earlier line. A raw string and a block comment each start above the line
// under test and end below it, so a // on that line is inside that token and no
// token ends at the column the text appears to offer. The fixture is a real Go
// file in a temp dir, parsed here so it cannot quietly stop being one.
func TestCoverageArmsEndSpansLines(t *testing.T) {
	const fixture = "package spanfixture\n\n" +
		// A raw string: the // on its middle line is inside the literal.
		"func raw() string {\n" +
		"\treturn \x60first\n" +
		"\tline2 // not a comment\n" +
		"last\x60\n" +
		"}\n\n" +
		// A block comment: the // on its middle line is inside the comment.
		"/*\n" +
		"\tif err != nil { // note\n" +
		"\t\treturn err\n" +
		"\t}\n" +
		"*/\n\n" +
		"func plain(err error) error {\n" +
		"\tif err != nil {\n" +
		"\t\treturn err // real\n" +
		"\t}\n" +
		"\treturn nil\n" +
		"}\n\n" +
		"func sum(a, b int) int {\n" +
		"\treturn a + b\n" +
		"}\n"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "spans.go"), []byte(fixture), 0o600); err != nil {
		t.Fatalf("spans.go: %v", err)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "spans.go", []byte(fixture), 0); err != nil {
		t.Fatalf("the fixture is not a Go file: %v", err)
	}
	src := coverageArmsRead(t, dir, "spans.go")
	// Refused: a // that only looks like a comment, on a line whose enclosing
	// token opened above it.
	for _, c := range []struct{ name, marker string }{
		{"a line inside a raw string", "// not a comment"},
		{"a line inside a block comment", "// note"},
	} {
		lineNo, text := armLineWith(t, src.lines, c.marker)
		if !src.spansLine(lineNo) {
			t.Fatalf("%s: no token spans line %d, so nothing opened above it", c.name, lineNo)
		}
		if col := armSpaceBefore(t, text, c.marker); src.endOK(lineNo, col) {
			t.Errorf("%s: the guard accepted %d.%d, a // inside a token that opened earlier", c.name, lineNo, col)
		}
	}
	// Accepted: the span a trailing comment really produces, so the refusals
	// above are not just the whole rule refusing everything.
	lineNo, text := armLineWith(t, src.lines, "// real")
	if col := armSpaceBefore(t, text, "// real"); !src.endOK(lineNo, col) {
		t.Errorf("the guard refused %d.%d, the span a trailing comment really produces", lineNo, col)
	}
	// Refused: the space after a token that no comment follows.
	lineNo, text = armLineWith(t, src.lines, "a + b")
	if col := armSpaceBefore(t, text, "+"); src.endOK(lineNo, col) {
		t.Errorf("the guard accepted %d.%d, a space between two tokens", lineNo, col)
	}
}

// spansLine reports whether one token starts above line and ends below it.
func (s *coverageArmsSource) spansLine(line int) bool {
	for _, tok := range s.tokens {
		if tok.startLine < line && tok.endLine > line {
			return true
		}
	}
	return false
}

// armLineWith returns the 1-based number and the text of the last line
// carrying marker.
func armLineWith(t *testing.T, lines []string, marker string) (int, string) {
	t.Helper()
	lineNo, text := 0, ""
	for i, line := range lines {
		if strings.Contains(line, marker) {
			lineNo, text = i+1, line
		}
	}
	if lineNo == 0 {
		t.Fatalf("the fixture has no line carrying %q", marker)
	}
	return lineNo, text
}

// armSpaceBefore returns the 1-based column of the space or tab just before the
// first marker on line.
func armSpaceBefore(t *testing.T, line, marker string) int {
	t.Helper()
	k := strings.Index(line, marker)
	if k < 1 || (line[k-1] != ' ' && line[k-1] != '\t') {
		t.Fatalf("%q: no space before %q", line, marker)
	}
	return k
}

// coverageArmsCIStep pins the workflow step that runs this test. The step
// sets DISPATCH_COVER_ARMS_PROFILE; without it this test still passes against
// the tree alone, so deleting that one line would silently turn the
// merged-profile half off. The step lives in a protected file, so this test is
// what keeps it honest without a workflow edit.
func coverageArmsCIStep(t *testing.T, root string) {
	t.Helper()
	name := filepath.Join(root, ".forgejo", "workflows", "ci.yml")
	src, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("read the workflow: %v", err)
	}
	lines := strings.Split(string(src), "\n")
	const marker = "      - name: coverage arm table"
	start := -1
	for i, line := range lines {
		if line != marker {
			continue
		}
		if start >= 0 {
			t.Fatalf("%s:%d: a second coverage arm table step", name, i+1)
		}
		start = i
	}
	if start < 0 {
		t.Fatalf("%s: no coverage arm table step", name)
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "      - ") {
			end = i
			break
		}
	}
	step := lines[start:end]
	// A step that tolerates its own failure, or that carries a condition,
	// would leave a broken run green, so the two keys are refused outright.
	for i, line := range step {
		if len(line)-len(strings.TrimLeft(line, " ")) != 8 {
			continue
		}
		key, value, _ := strings.Cut(strings.TrimSpace(line), ":")
		switch key {
		case "continue-on-error":
			if strings.TrimSpace(value) != "false" {
				t.Fatalf("%s:%d: the coverage arm table step may fail without failing the run, so a dropped profile would go unnoticed", name, start+i+1)
			}
		case "if":
			t.Fatalf("%s:%d: the coverage arm table step is conditional, so it can be skipped without failing the run", name, start+i+1)
		}
	}
	profile := ""
	for _, line := range step {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if ok && k == "DISPATCH_COVER_ARMS_PROFILE" {
			profile = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	if profile == "" {
		t.Fatalf("%s:%d: the coverage arm table step does not set DISPATCH_COVER_ARMS_PROFILE, so the test would check the tree only", name, start+1)
	}
	if !strings.Contains(strings.Join(step, "\n"), "-run '^TestCoverageArms$'") {
		t.Fatalf("%s:%d: the coverage arm table step does not run TestCoverageArms", name, start+1)
	}
}

// coverageArmsRoot is the module root, three directories above this file.
func coverageArmsRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("the test file's own path is not available")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

// readCoverageArms parses the table. A row is seven tab-separated fields; a
// line starting with # is a comment, except the scope line.
func readCoverageArms(t *testing.T, name string) coverageArms {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatalf("open the arm table: %v", err)
	}
	defer f.Close()
	var table coverageArms
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		s := sc.Text()
		if strings.HasPrefix(s, "# scope:") {
			table.scope = strings.Fields(strings.TrimPrefix(s, "# scope:"))
			continue
		}
		if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "package\t") {
			continue
		}
		fields := strings.Split(s, "\t")
		if len(fields) != 7 {
			t.Fatalf("%s:%d: %d fields, want 7", name, line, len(fields))
		}
		stmts, err := strconv.Atoi(fields[4])
		if err != nil || stmts < 1 {
			t.Fatalf("%s:%d: statements %q is not a whole number of 1 or more", name, line, fields[4])
		}
		table.rows = append(table.rows, coverageArm{
			pkg: fields[0], file: fields[1], block: fields[2],
			fn: fields[3], stmts: stmts, class: fields[5], proof: fields[6],
		})
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read the arm table: %v", err)
	}
	if len(table.scope) == 0 {
		t.Fatalf("%s: no scope line", name)
	}
	if len(table.rows) == 0 {
		t.Fatalf("%s: no rows", name)
	}
	return table
}

// coverageArmSpan is a block's four position numbers, as a profile prints
// them: start.line,start.col,end.line,end.col.
type coverageArmSpan struct {
	startLine, startCol, endLine, endCol int
}

// String names the block the way the profile does.
func (s coverageArmSpan) String() string {
	return fmt.Sprintf("%d.%d,%d.%d", s.startLine, s.startCol, s.endLine, s.endCol)
}

// coverageArmsSpan turns "53.3,55.1" into its four numbers.
func coverageArmsSpan(t *testing.T, where, block string) coverageArmSpan {
	t.Helper()
	parts := strings.Split(block, ",")
	if len(parts) != 2 {
		t.Fatalf("%s: block %q is not <start>,<end>", where, block)
	}
	start := strings.Split(parts[0], ".")
	end := strings.Split(parts[1], ".")
	if len(start) != 2 || len(end) != 2 {
		t.Fatalf("%s: block %q is not <line>.<col>,<line>.<col>", where, block)
	}
	var nums [4]int
	for i, s := range []string{start[0], start[1], end[0], end[1]} {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			t.Fatalf("%s: block %q has a bad position %q", where, block, s)
		}
		nums[i] = n
	}
	return coverageArmSpan{startLine: nums[0], startCol: nums[1], endLine: nums[2], endCol: nums[3]}
}

// coverageArmsEnd checks a block's end position against the source file. It
// accepts column 1, one past the line's last byte, a byte that is { or }, and a
// column one past the end of a token when only spaces or tabs separate it from
// a real comment token; the last of those is decided on the whole file's token
// stream, and coverageArmsSource.endOK owns the rule. Anything else is refused.
// A +1 that happens to land on a brace passes here, so the tree-only run cannot
// catch that one; the profile lookup can, which is why CI names a profile.
func coverageArmsEnd(t *testing.T, root, where, file string, span coverageArmSpan) {
	t.Helper()
	src := coverageArmsRead(t, root, file)
	if span.endLine < 1 || span.endLine > len(src.lines) {
		t.Fatalf("%s: the block ends on line %d, outside %s", where, span.endLine, file)
	}
	if !src.endOK(span.endLine, span.endCol) {
		t.Fatalf("%s: the block ends at %d.%d, not a statement or brace boundary", where, span.endLine, span.endCol)
	}
}

// coverageArmsSource is a scanned source file: its text, its lines, the byte
// offset of each line's first byte, and every token the scanner emitted, in
// order, with the lines each token starts and ends on.
type coverageArmsSource struct {
	text   string
	lines  []string
	offset []int
	tokens []coverageArmsToken
}

// coverageArmsToken is one token of a scanned file, as byte offsets into it.
type coverageArmsToken struct {
	start, end int
	startLine  int
	endLine    int
	comment    bool
}

// coverageArmsScan scans text as a whole file. Scanning the file rather than
// one line is what makes a // that is not a comment refusable: a raw string or
// a block comment that opens on an earlier line is a single token that starts
// before the line and ends after it, so no token ends at the column the line's
// text appears to offer. Scanner errors are ignored: an error is reported at a
// position and neither moves nor retracts a token already emitted, so the
// offsets the guard compares against stay correct.
func coverageArmsScan(text string) *coverageArmsSource {
	src := &coverageArmsSource{text: text, lines: strings.Split(text, "\n")}
	src.offset = make([]int, len(src.lines))
	off := 0
	for i, line := range src.lines {
		src.offset[i] = off
		off += len(line) + 1
	}
	fset := token.NewFileSet()
	file := fset.AddFile("", -1, len(text))
	var s scanner.Scanner
	s.Init(file, []byte(text), func(token.Position, string) {}, scanner.ScanComments)
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			return src
		}
		if lit == "" {
			lit = tok.String()
		}
		start := file.Offset(pos)
		end := start + len(lit)
		src.tokens = append(src.tokens, coverageArmsToken{
			start:     start,
			end:       end,
			startLine: src.lineOf(start),
			endLine:   src.lineOf(end - 1),
			comment:   tok == token.COMMENT,
		})
	}
}

// lineOf returns the 1-based line holding the byte at off.
func (s *coverageArmsSource) lineOf(off int) int {
	return sort.Search(len(s.offset), func(i int) bool { return s.offset[i] > off })
}

// coverageArmsSources caches one scan per file, so a table of rows spread over
// a handful of files is scanned once per file. No test here runs in parallel.
var coverageArmsSources = make(map[string]*coverageArmsSource)

// coverageArmsRead scans a module-relative file once and returns the scan.
func coverageArmsRead(t *testing.T, root, file string) *coverageArmsSource {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(file))
	if src, ok := coverageArmsSources[path]; ok {
		return src
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	src := coverageArmsScan(string(raw))
	coverageArmsSources[path] = src
	return src
}

// endOK reports whether the arm table may end a block at endCol on 1-based
// endLine. It accepts column 1, len(line)+1, and a byte that is { or }.
//
// It also accepts a column that is exactly one past the end of a non-comment
// token, when only spaces or tabs separate it from the start of a comment
// token. Both lookups are on the file's token stream, so a token opened on an
// earlier line is still seen: a // inside a string literal, a raw string, or a
// block comment is inside that token and no token ends one byte before it, and
// a second marker inside a comment is inside the comment token. The check
// exists because the toolchain prints a span one past a statement whose line
// carries a trailing comment (store.go:167 prints 167.3,167.13), and this
// helper must not reject it.
//
// The { or } branch is a byte test, not a token test, so a brace inside a
// comment or a string literal passes it; a profile prints no such column, and
// the profile lookup is what refuses a row that names one. Likewise a +1 that
// lands on a brace passes here, which is why CI names a profile.
func (s *coverageArmsSource) endOK(endLine, endCol int) bool {
	if endLine < 1 || endLine > len(s.lines) {
		return false
	}
	line := s.lines[endLine-1]
	if endCol == 1 || endCol == len(line)+1 {
		return true
	}
	if endCol < 1 || endCol > len(line) {
		return false
	}
	switch line[endCol-1] {
	case '{', '}':
		return true
	}
	// endCol is 1-based, the offsets are 0-based.
	off := s.offset[endLine-1] + endCol - 1
	for i, tok := range s.tokens {
		if tok.end > off {
			return false
		}
		if tok.comment || tok.end != off {
			continue
		}
		if i+1 == len(s.tokens) {
			return false
		}
		next := s.tokens[i+1]
		if !next.comment {
			return false
		}
		rest := off
		for rest < next.start && (s.text[rest] == ' ' || s.text[rest] == '\t') {
			rest++
		}
		return rest == next.start
	}
	return false
}

// coverageArmsParse parses a module-relative file once.
func coverageArmsParse(t *testing.T, fset *token.FileSet, root, file string, files map[string]*ast.File) *ast.File {
	t.Helper()
	if af, ok := files[file]; ok {
		return af
	}
	af, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(file)), nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	files[file] = af
	return af
}

// coverageArmsFunc is the name of the function whose body holds the block's
// start, or "" when no function does.
func coverageArmsFunc(t *testing.T, fset *token.FileSet, af *ast.File, where string, line, col int) string {
	t.Helper()
	tf := fset.File(af.Pos())
	if tf == nil || line < 1 || line > tf.LineCount() {
		t.Fatalf("%s: line %d is outside the file", where, line)
	}
	pos := tf.LineStart(line) + token.Pos(col-1)
	for _, decl := range af.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		if fd.Body.Pos() <= pos && pos <= fd.Body.End() {
			return fd.Name.Name
		}
	}
	return ""
}

// coverageArmsTests is the set of test functions in a package's test files.
func coverageArmsTests(t *testing.T, root, pkg string) map[string]bool {
	t.Helper()
	dir := filepath.Join(root, filepath.FromSlash(pkg))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("%s: %v", pkg, err)
	}
	names := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		af, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, entry.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("%s: %v", entry.Name(), err)
		}
		for _, decl := range af.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if ok && strings.HasPrefix(fd.Name.Name, "Test") {
				names[fd.Name.Name] = true
			}
		}
	}
	return names
}

// coverageArmsModule is the module path from go.mod.
func coverageArmsModule(t *testing.T, root string) string {
	t.Helper()
	f, err := os.Open(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("open go.mod: %v", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		t.Fatalf("go.mod is empty")
	}
	line := sc.Text()
	if !strings.HasPrefix(line, "module ") {
		t.Fatalf("go.mod starts with %q, want the module line", line)
	}
	return strings.TrimSpace(strings.TrimPrefix(line, "module "))
}

// coverageArmsProfile merges one profile into blocks, keeping the highest
// count for a block, because a block's statement is covered if either the
// test run or the binary run took it.
func coverageArmsProfile(t *testing.T, name, module string, blocks map[string]*coverageArmBlock) {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatalf("open profile %s: %v", name, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		s := sc.Text()
		if s == "" || strings.HasPrefix(s, "mode:") {
			continue
		}
		colon := strings.Index(s, ":")
		if colon < 1 {
			t.Fatalf("%s:%d: no file", name, line)
		}
		file := strings.TrimPrefix(s[:colon], module+"/")
		fields := strings.Fields(s[colon+1:])
		if len(fields) != 3 {
			t.Fatalf("%s:%d: %d fields after the file, want a block, statements and a count", name, line, len(fields))
		}
		stmts, err := strconv.Atoi(fields[1])
		if err != nil {
			t.Fatalf("%s:%d: statements %q", name, line, fields[1])
		}
		count, err := strconv.Atoi(fields[2])
		if err != nil {
			t.Fatalf("%s:%d: count %q", name, line, fields[2])
		}
		where := file + " " + fields[0]
		if b, ok := blocks[where]; ok {
			if count > b.count {
				b.count = count
			}
			continue
		}
		blocks[where] = &coverageArmBlock{stmts: stmts, count: count}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read profile %s: %v", name, err)
	}
}
