// Command covergate is CI's coverage gate. It merges Go coverage profiles
// (the test run's and the real binary's), drops the paths listed in the
// exclusions file, prints coverage per package, and fails when the total
// statement coverage is under the floor, or when a listed package is under
// its own floor.
//
//	covergate -floor ci/coverage-floor -exclusions ci/coverage-exclusions cover.out [more.out …]
//
// The floor file's first line is the total percentage. Each line after it
// holds one package to its own floor: "<package> <percent>", where the
// package is written as the table prints it (module-relative). A floor of
// 100 means every statement in that package. Every percentage is compared
// as exact thousandths of a percent, so a value exactly at its floor passes.
//
// A package line may carry a third field, the least number of covered
// statements the package must keep: "<package> <percent> <minimum>". A
// percentage alone holds a package as it grows, but not as it shrinks: a
// package cut from 10 statements to 2, both covered, is 100% and would pass
// a floor of 80. The minimum is that second dimension, compared as a plain
// statement count, so a package exactly at its minimum passes. It is
// optional, so a floor file with two-field lines still reads; a line that
// gives one must give a whole number of 1 or more.
//
// Exit codes: 0 at or over every floor and minimum, 1 under one, 2 bad
// input (a missing or malformed file, an exclusion with no reason or
// matching nothing, a package floor naming no measured package, listed
// twice, out of 0-100, a minimum that is not a whole number of 1 or more,
// or profiles with no statements).
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
)

const (
	exitBelow = 1
	exitInput = 2
)

// exit is os.Exit, swapped in a test so main itself runs in-process.
var exit = os.Exit

func main() { exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("covergate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	floorFile := fs.String("floor", "ci/coverage-floor", "file holding the minimum total and per-package percentages")
	exclFile := fs.String("exclusions", "ci/coverage-exclusions", "file of excluded paths, each with its reason")
	module := fs.String("module", "github.com/VBCDX/dispatch", "the module path profiles name files under")
	if err := fs.Parse(args); err != nil {
		return exitInput
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(stderr, "covergate: no coverage profiles given")
		return exitInput
	}
	floor, pkgFloors, err := readFloor(*floorFile)
	if err != nil {
		fmt.Fprintf(stderr, "covergate: %v\n", err)
		return exitInput
	}
	excl, err := readExclusions(*exclFile)
	if err != nil {
		fmt.Fprintf(stderr, "covergate: %v\n", err)
		return exitInput
	}
	blocks := map[string]block{}
	for _, p := range fs.Args() {
		if err := readProfile(p, *module, blocks); err != nil {
			fmt.Fprintf(stderr, "covergate: %v\n", err)
			return exitInput
		}
	}
	rep, err := summarize(blocks, excl)
	if err != nil {
		fmt.Fprintf(stderr, "covergate: %v\n", err)
		return exitInput
	}
	// A package floor that names nothing measured is a stale or misspelt
	// line: it would pass silently, so it is refused like an unused
	// exclusion.
	if err := checkFloorPackages(*floorFile, pkgFloors, rep); err != nil {
		fmt.Fprintf(stderr, "covergate: %v\n", err)
		return exitInput
	}
	rep.write(stdout)
	below := false
	if underFloor(&rep.all, floor) {
		fmt.Fprintf(stdout, "FAIL: total %.1f%% is under the floor %g%% (%s)\n", rep.percent(), pct(floor), *floorFile)
		below = true
	} else {
		fmt.Fprintf(stdout, "ok: total %.1f%%, floor %g%%\n", rep.percent(), pct(floor))
		if raiseHint(&rep.all, floor) {
			fmt.Fprintf(stdout, "the floor can rise to %.1f (it only rises; 100 is the target)\n", pct(raisedTo(&rep.all)))
		}
	}
	for _, pkg := range sortedKeys(pkgFloors) {
		t, pf := rep.pkgs[pkg], pkgFloors[pkg]
		pctUnder := underFloor(t, pf.percent)
		countUnder := t.covered < pf.min
		if !pctUnder && !countUnder {
			continue
		}
		below = true
		// One line per package, naming every requirement it missed: a
		// package can be under its floor, under its minimum, or both, and
		// fixing one is not fixing the other.
		var miss string
		switch {
		case pctUnder && countUnder:
			miss = fmt.Sprintf("is under its floor %g%% and its minimum of %d covered statements", pct(pf.percent), pf.min)
		case pctUnder:
			miss = fmt.Sprintf("is under its floor %g%%", pct(pf.percent))
		default:
			miss = fmt.Sprintf("is under its minimum of %d covered statements", pf.min)
		}
		fmt.Fprintf(stdout, "FAIL: %s %d/%d (%.1f%%) %s (%s)\n",
			pkg, t.covered, t.total, t.percent(), miss, *floorFile)
		for _, b := range rep.uncovered[pkg] {
			fmt.Fprintf(stdout, "  %s:%s (%d statement%s)\n", b.file, b.span, b.stmts, plural(b.stmts))
		}
	}
	if below {
		return exitBelow
	}
	for _, pkg := range sortedKeys(pkgFloors) {
		t, pf := rep.pkgs[pkg], pkgFloors[pkg]
		if raiseHint(t, pf.percent) {
			fmt.Fprintf(stdout, "the %s floor can rise to %.1f (it only rises; 100 is the target)\n", pkg, pct(raisedTo(t)))
		}
	}
	return 0
}

// truncate1 is p rounded down to one decimal, so a raised floor never
// sits above what was measured.
func truncate1(p float64) float64 { return math.Floor(p*10+1e-9) / 10 }

// raisedTo is t's percentage truncated to one decimal, in thousandths: the
// value the raise hint may name.
func raisedTo(t *tally) int64 { return int64(math.Round(truncate1(t.percent()) * 1000)) }

// raiseHint reports whether t is at least 0.1 above floor, so the floor can
// rise by at least a tenth.
func raiseHint(t *tally, floor int64) bool { return raisedTo(t) >= floor+100 }

// pct turns exact thousandths of a percent back into the percentage as the
// floor file writes it.
func pct(t int64) float64 { return float64(t) / 1000 }

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// pkgFloor is one package's floor: the least percentage of its statements
// the tests must cover, and the least number of covered statements it must
// keep. min is 0 when the line gives no minimum, which puts no floor on the
// count.
type pkgFloor struct {
	percent int64
	min     int
}

// readFloor reads the total from the first meaningful line of the floor
// file, then one "<package> <percent> [minimum covered statements]" line
// per package held to its own floor. Comments and blank lines are skipped
// anywhere.
func readFloor(name string) (total int64, pkgs map[string]pkgFloor, err error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return 0, nil, err
	}
	pkgs = map[string]pkgFloor{}
	seenTotal := false
	for i, raw := range strings.Split(string(b), "\n") {
		n := i + 1
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if !seenTotal {
			if len(fields) != 1 {
				return 0, nil, fmt.Errorf("%s:%d: the total comes first, alone on its line, then one \"<package> <percent> [minimum]\" line per package; got %q", name, n, line)
			}
			v, ok := thousandths(line)
			if !ok {
				return 0, nil, fmt.Errorf("%s:%d: the floor is a percentage from 0 to 100, got %q", name, n, line)
			}
			total, seenTotal = v, true
			continue
		}
		if len(fields) != 2 && len(fields) != 3 {
			return 0, nil, fmt.Errorf("%s:%d: a package floor is \"<package> <percent>\", with an optional third field for the least covered statements it must keep; got %q", name, n, line)
		}
		if _, dup := pkgs[fields[0]]; dup {
			return 0, nil, fmt.Errorf("%s:%d: %s is listed twice", name, n, fields[0])
		}
		v, ok := thousandths(fields[1])
		if !ok {
			return 0, nil, fmt.Errorf("%s:%d: %s's floor is a percentage from 0 to 100, got %q", name, n, fields[0], fields[1])
		}
		pf := pkgFloor{percent: v}
		if len(fields) == 3 {
			// A minimum of 0 says nothing and would let any package pass;
			// a fraction or a word is a typo. Both are refused, like every
			// other line that cannot mean what it says.
			m, err := strconv.Atoi(fields[2])
			if err != nil || m < 1 {
				return 0, nil, fmt.Errorf("%s:%d: %s's minimum is a whole number of covered statements, 1 or more; got %q", name, n, fields[0], fields[2])
			}
			pf.min = m
		}
		pkgs[fields[0]] = pf
	}
	if !seenTotal {
		return 0, nil, fmt.Errorf("%s: the floor is a percentage from 0 to 100, got nothing", name)
	}
	return total, pkgs, nil
}

// thousandths parses one percentage to exact thousandths (86.4 is 86400), so
// every comparison is integer arithmetic and a value exactly at its floor
// passes. Written so NaN fails it too: every comparison with NaN is false.
func thousandths(s string) (int64, bool) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || !(f >= 0 && f <= 100) {
		return 0, false
	}
	return int64(math.Round(f * 1000)), true
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// checkFloorPackages refuses a floor line whose package the profiles do
// not measure, and one whose package has no statements: a 0/0 floor would
// pass without measuring anything, and a minimum for it would measure
// nothing either.
func checkFloorPackages(name string, pkgs map[string]pkgFloor, rep *report) error {
	for _, pkg := range sortedKeys(pkgs) {
		if t := rep.pkgs[pkg]; t == nil || t.total == 0 {
			return fmt.Errorf("%s names %q, which is not a package with statements the profiles measure; remove the line", name, pkg)
		}
	}
	return nil
}

// underFloor reports whether t is under floor, both in exact thousandths of a
// percent. One rule covers the total and a package. A floor of 100 means every
// statement; every other floor compares integer statement counts, so a package
// at 324 of 375 statements is exactly at a floor of 86.4 and passes. The count
// comparison is why: 100*covered is exact, while floor*total in float64 rounds
// (86.4*375 is 32400.000000000004), which fails a value exactly at its floor.
func underFloor(t *tally, floor int64) bool {
	if floor >= 100000 {
		return t.covered != t.total
	}
	return 100000*int64(t.covered) < floor*int64(t.total)
}

// exclusion is one line of the exclusions file: a module-relative path
// (a file, or a directory ending in /) and why it is not measured.
type exclusion struct {
	path, reason string
	line         int
	used         bool
	web          bool // a web/ line: the web gate's, never applied here
}

func (e *exclusion) matches(rel string) bool {
	if strings.HasSuffix(e.path, "/") {
		return strings.HasPrefix(rel, e.path)
	}
	return rel == e.path
}

func readExclusions(name string) ([]*exclusion, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []*exclusion
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// The path ends at the first space or tab, as web/vite.config.ts reads it.
		p, reason := line, ""
		if i := strings.IndexAny(line, " \t"); i >= 0 {
			p, reason = line[:i], line[i+1:]
		}
		reason = strings.TrimSpace(reason)
		if reason == "" {
			return nil, fmt.Errorf("%s:%d: %s has no reason; every exclusion says why", name, n, p)
		}
		if path.Clean(p) != strings.TrimSuffix(p, "/") || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "..") {
			return nil, fmt.Errorf("%s:%d: %q is not a clean module-relative path", name, n, p)
		}
		// The file is shared with the web gate: a web/ line is checked
		// here like any other, but excludes nothing from the Go profile
		// (web/vite.config.ts applies it), so it is never "unused".
		web := strings.HasPrefix(p, "web/")
		out = append(out, &exclusion{path: p, reason: reason, line: n, web: web, used: web})
	}
	return out, sc.Err()
}

// block is one profile block: its statement count and whether any run
// executed it.
type block struct {
	file    string // module-relative
	span    string // the position's range, "a.b,c.d"
	stmts   int
	covered bool
}

func readProfile(name, module string, into map[string]block) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "mode: ") {
		return fmt.Errorf("%s: not a Go coverage profile (no mode line)", name)
	}
	for n := 2; sc.Scan(); n++ {
		line := sc.Text()
		if line == "" {
			continue
		}
		pos, stmts, count, err := parseLine(line)
		if err != nil {
			return fmt.Errorf("%s:%d: %v", name, n, err)
		}
		file, span, _ := strings.Cut(pos, ":")
		rel, ok := strings.CutPrefix(file, module+"/")
		if ok && path.Clean(rel) != rel {
			return fmt.Errorf("%s:%d: %s is not a clean path in module %s", name, n, file, module)
		}
		if !ok {
			return fmt.Errorf("%s:%d: %s is outside module %s", name, n, file, module)
		}
		b := into[pos]
		b.file, b.span, b.stmts = rel, span, stmts
		b.covered = b.covered || count > 0
		into[pos] = b
	}
	return sc.Err()
}

// parseLine splits "file:a.b,c.d stmts count".
func parseLine(line string) (pos string, stmts, count int, err error) {
	f := strings.Fields(line)
	if len(f) != 3 || !strings.Contains(f[0], ":") {
		return "", 0, 0, errors.New("a block line is \"file:range statements count\"")
	}
	stmts, err1 := strconv.Atoi(f[1])
	count, err2 := strconv.Atoi(f[2])
	if err1 != nil || err2 != nil || stmts < 0 || count < 0 {
		return "", 0, 0, errors.New("statements and count are non-negative integers")
	}
	return f[0], stmts, count, nil
}

type tally struct{ covered, total int }

func (t *tally) percent() float64 { return 100 * float64(t.covered) / float64(t.total) }

type report struct {
	pkgs map[string]*tally
	all  tally
	// uncovered holds, per package, the blocks no run executed, for the
	// failure message.
	uncovered map[string][]block
}

func (r *report) percent() float64 { return r.all.percent() }

func summarize(blocks map[string]block, excl []*exclusion) (*report, error) {
	r := &report{pkgs: map[string]*tally{}, uncovered: map[string][]block{}}
	for _, b := range blocks {
		if excluded(b.file, excl) {
			continue
		}
		pkg := path.Dir(b.file)
		t := r.pkgs[pkg]
		if t == nil {
			t = &tally{}
			r.pkgs[pkg] = t
		}
		t.total += b.stmts
		r.all.total += b.stmts
		if b.covered {
			t.covered += b.stmts
			r.all.covered += b.stmts
		} else {
			r.uncovered[pkg] = append(r.uncovered[pkg], b)
		}
	}
	for _, e := range excl {
		if !e.used {
			return nil, fmt.Errorf("exclusion line %d (%s) matches nothing in the profiles; remove it", e.line, e.path)
		}
	}
	if r.all.total == 0 {
		return nil, errors.New("the profiles have no statements left to measure")
	}
	for pkg := range r.uncovered {
		sort.Slice(r.uncovered[pkg], func(i, j int) bool {
			a, b := r.uncovered[pkg][i], r.uncovered[pkg][j]
			if a.file != b.file {
				return a.file < b.file
			}
			return a.span < b.span
		})
	}
	return r, nil
}

func excluded(file string, excl []*exclusion) bool {
	hit := false
	for _, e := range excl {
		if !e.web && e.matches(file) {
			e.used = true
			hit = true
		}
	}
	return hit
}

func (r *report) write(w io.Writer) {
	names := make([]string, 0, len(r.pkgs))
	for p := range r.pkgs {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		t := r.pkgs[p]
		if t.total == 0 {
			continue // only empty blocks: nothing to measure
		}
		fmt.Fprintf(w, "%-36s %5d/%-5d %5.1f%%\n", p, t.covered, t.total, t.percent())
	}
	fmt.Fprintf(w, "%-36s %5d/%-5d %5.1f%%\n", "total", r.all.covered, r.all.total, r.percent())
}
