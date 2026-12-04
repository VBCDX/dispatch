package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const mod = "github.com/VBCDX/dispatch"

// fixture writes the floor, exclusions and profiles into a temp dir and
// returns the arguments for run.
type fixture struct {
	t        *testing.T
	dir      string
	floor    string
	excl     string
	profiles []string
}

func newFixture(t *testing.T, floor, excl string, profiles ...string) *fixture {
	return &fixture{t: t, dir: t.TempDir(), floor: floor, excl: excl, profiles: profiles}
}

func (f *fixture) write(name, body string) string {
	p := filepath.Join(f.dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fixture) run(extra ...string) (int, string, string) {
	args := []string{"-floor", f.write("floor", f.floor), "-exclusions", f.write("excl", f.excl)}
	args = append(args, extra...)
	for i, p := range f.profiles {
		args = append(args, f.write("p"+string(rune('0'+i)), p))
	}
	var out, errb bytes.Buffer
	rc := run(args, &out, &errb)
	return rc, out.String(), errb.String()
}

// prof builds a profile from "file stmts count" triples; each line is its
// own block.
func prof(lines ...string) string {
	var b strings.Builder
	b.WriteString("mode: atomic\n")
	for i, l := range lines {
		f := strings.Fields(l)
		b.WriteString(mod + "/" + f[0] + ":" + string(rune('1'+i)) + ".1,9.2 " + f[1] + " " + f[2] + "\n")
	}
	return b.String()
}

func TestTotalAgainstTheFloor(t *testing.T) {
	// a/x.go: 3 of 4 statements covered = 75%.
	p := prof("a/x.go 3 1", "a/x.go 1 0")
	for _, c := range []struct {
		floor string
		rc    int
		want  string
	}{
		{"75", 0, "ok: total 75.0%, floor 75%"},
		{"74.9", 0, "ok: total 75.0%"},
		{"75.1", exitBelow, "FAIL: total 75.0% is under the floor 75.1%"},
		{"75.01", exitBelow, "FAIL: total 75.0% is under the floor 75.01%"},
		{"100", exitBelow, "FAIL: total 75.0% is under the floor 100%"},
		{"0", 0, "the floor can rise to 75.0"},
	} {
		rc, out, _ := newFixture(t, c.floor+"\n", "", p).run()
		if rc != c.rc || !strings.Contains(out, c.want) {
			t.Errorf("floor %s: rc %d, out %q; want rc %d with %q", c.floor, rc, out, c.rc, c.want)
		}
	}
}

func TestNoRaiseHintAtTheFloor(t *testing.T) {
	rc, out, _ := newFixture(t, "74.95", "", prof("a/x.go 3 1", "a/x.go 1 0")).run()
	if rc != 0 || strings.Contains(out, "can rise") {
		t.Fatalf("rc %d, out %q: under 0.1 above the floor, no raise hint", rc, out)
	}
}

func TestPerPackageTable(t *testing.T) {
	rc, out, _ := newFixture(t, "0", "", prof("a/x.go 2 1", "b/c/y.go 2 0", "a/z.go 0 0")).run()
	if rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	for _, want := range []string{"a     ", "    2/2     100.0%", "b/c ", "    0/2       0.0%", "total", "    2/4      50.0%"} {
		if !strings.Contains(out, want) {
			t.Errorf("table lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "a ") > strings.Index(out, "b/c") {
		t.Errorf("packages are not sorted:\n%s", out)
	}
}

func TestEmptyPackageIsNotPrinted(t *testing.T) {
	_, out, _ := newFixture(t, "0", "", prof("a/x.go 1 1", "e/y.go 0 0")).run()
	if strings.Contains("\n"+out, "\ne ") || strings.Contains(out, "NaN") {
		t.Fatalf("a package with no statements was printed:\n%s", out)
	}
}

// The test run and the binary each write a profile: a block either one ran
// counts once, as covered.
func TestProfilesMerge(t *testing.T) {
	unit := prof("a/x.go 3 0", "a/x.go 1 1")
	bin := prof("a/x.go 3 5", "a/x.go 1 0")
	rc, out, _ := newFixture(t, "100", "", unit, bin).run()
	if rc != 0 || !strings.Contains(out, "4/4") {
		t.Fatalf("rc %d, out %q: the merge should cover all 4 statements once", rc, out)
	}
	rc, out, _ = newFixture(t, "100", "", unit).run()
	if rc != exitBelow || !strings.Contains(out, "1/4") {
		t.Fatalf("rc %d, out %q: one profile alone covers 1/4", rc, out)
	}
}

func TestExclusions(t *testing.T) {
	p := prof("a/x.go 4 1", "a/xtest/h.go 6 0", "b/gen.go 5 0")
	for _, c := range []struct {
		name, excl string
		rc         int
		want       string // in stdout for rc 0/1, in stderr for rc 2
	}{
		{"none", "", exitBelow, "4/15"},
		{"a directory", "a/xtest/ test helper, exercised by its users\n", exitBelow, "4/9"},
		{"a file", "b/gen.go generated\n", exitBelow, "4/10"},
		{"both, with comments and blanks", "# why\n\na/xtest/ helper\nb/gen.go generated\n", 0, "4/4"},
		{"no reason", "a/xtest/\n", exitInput, "a/xtest/ has no reason"},
		{"reason only spaces", "a/xtest/    \n", exitInput, "has no reason"},
		{"matches nothing", "a/gone.go removed long ago\n", exitInput, "matches nothing"},
		{"a directory without the slash is a file", "a/xtest helper\n", exitInput, "matches nothing"},
		{"absolute", "/a/x.go reason\n", exitInput, "not a clean module-relative path"},
		{"climbs out", "../a/x.go reason\n", exitInput, "not a clean module-relative path"},
		{"not clean", "a/./x.go reason\n", exitInput, "not a clean module-relative path"},
		{"a tab before the reason", "b/gen.go\tgenerated\n", exitBelow, "4/10"},
		{"a directory matches only from the start", "xtest/ not this one\n", exitInput, "matches nothing"},
		// The file is shared with the web gate (web/vite.config.ts).
		{"a web line beside a Go one", "a/xtest/ helper\nweb/src/gen.ts generated by the build\n", exitBelow, "4/9"},
		{"only web lines", "web/src/gen.ts generated\nweb/src/vendor/ third-party\n", exitBelow, "4/15"},
		{"a web line with no reason", "web/src/gen.ts\n", exitInput, "web/src/gen.ts has no reason"},
		{"a web line that isn't clean", "web/../a/x.go sneaky\n", exitInput, "not a clean module-relative path"},
	} {
		rc, out, errs := newFixture(t, "100", c.excl, p).run()
		got := out
		if c.rc == exitInput {
			got = errs
		}
		if rc != c.rc || !strings.Contains(got, c.want) {
			t.Errorf("%s: rc %d, out %q, err %q; want rc %d with %q", c.name, rc, out, errs, c.rc, c.want)
		}
	}
}

func TestBadInput(t *testing.T) {
	good := prof("a/x.go 1 1")
	for _, c := range []struct {
		name, floor, profile string
		want                 string
	}{
		{"floor not a number", "lots", good, "the floor is a percentage"},
		{"floor over 100", "100.1", good, "the floor is a percentage"},
		{"floor negative", "-1", good, "the floor is a percentage"},
		{"floor NaN", "NaN", good, "the floor is a percentage"},
		{"floor nan", "nan", good, "the floor is a percentage"},
		{"floor Inf", "Inf", good, "the floor is a percentage"},
		{"floor +Inf", "+Inf", good, "the floor is a percentage"},
		{"floor -Inf", "-Inf", good, "the floor is a percentage"},
		{"a path climbing out of the module", "0", "mode: set\n" + mod + "/a/../../x.go:1.1,2.2 1 1\n", "not a clean path"},
		{"no mode line", "0", mod + "/a/x.go:1.1,2.2 1 1\n", "no mode line"},
		{"empty profile file", "0", "", "no mode line"},
		{"two fields", "0", "mode: set\n" + mod + "/a/x.go:1.1,2.2 1\n", "a block line is"},
		{"no position", "0", "mode: set\nx 1 1\n", "a block line is"},
		{"bad count", "0", "mode: set\n" + mod + "/a/x.go:1.1,2.2 1 x\n", "non-negative integers"},
		{"bad statements", "0", "mode: set\n" + mod + "/a/x.go:1.1,2.2 y 1\n", "non-negative integers"},
		{"negative count", "0", "mode: set\n" + mod + "/a/x.go:1.1,2.2 1 -1\n", "non-negative integers"},
		{"other module", "0", "mode: set\nexample.com/m/a.go:1.1,2.2 1 1\n", "outside module"},
		{"no statements", "0", "mode: set\n", "no statements left"},
	} {
		rc, _, errs := newFixture(t, c.floor, "", c.profile).run()
		if rc != exitInput || !strings.Contains(errs, c.want) {
			t.Errorf("%s: rc %d, err %q; want rc %d with %q", c.name, rc, errs, exitInput, c.want)
		}
	}
}

// The 0-100 range is checked on the parsed float, before the conversion to
// thousandths. A round-first guard would accept both out-of-range values:
// 100.0004 rounds to 100000 and -0.0001 rounds to 0, so a committed floor of
// -0.0001 would become a floor no run can fail. The whole matrix is here, so
// moving the check after the conversion fails this test.
func TestThousandthsRangeIsCheckedBeforeRounding(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int64
		ok   bool
	}{
		{"100.0004", 0, false},
		{"-0.0001", 0, false},
		{"100", 100000, true},
		{"86.4", 86400, true},
	} {
		got, ok := thousandths(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("thousandths(%q) = %d, %v; want %d, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestBlankLinesInAProfileAreSkipped(t *testing.T) {
	rc, out, _ := newFixture(t, "100", "", "mode: set\n\n"+mod+"/a/x.go:1.1,2.2 2 1\n\n").run()
	if rc != 0 || !strings.Contains(out, "2/2") {
		t.Fatalf("rc %d, out %q", rc, out)
	}
}

func TestEveryExclusionLeftOutWhenAllExcluded(t *testing.T) {
	rc, _, errs := newFixture(t, "0", "a/ everything\n", prof("a/x.go 1 1")).run()
	if rc != exitInput || !strings.Contains(errs, "no statements left") {
		t.Fatalf("rc %d, err %q: excluding everything must not pass", rc, errs)
	}
}

func TestMissingFilesAndArgs(t *testing.T) {
	var out, errb bytes.Buffer
	if rc := run([]string{"-floor", "x"}, &out, &errb); rc != exitInput || !strings.Contains(errb.String(), "no coverage profiles") {
		t.Errorf("no profiles: rc %d, err %q", rc, errb.String())
	}
	f := newFixture(t, "0", "", prof("a/x.go 1 1"))
	dir := f.dir
	missing := filepath.Join(dir, "missing")
	p := f.write("p", prof("a/x.go 1 1"))
	fl := f.write("floor", "0")
	ex := f.write("excl", "")
	for _, c := range []struct {
		name string
		args []string
	}{
		{"floor file", []string{"-floor", missing, "-exclusions", ex, p}},
		{"exclusions file", []string{"-floor", fl, "-exclusions", missing, p}},
		{"profile", []string{"-floor", fl, "-exclusions", ex, missing}},
	} {
		errb.Reset()
		if rc := run(c.args, &out, &errb); rc != exitInput || !strings.Contains(errb.String(), "missing") {
			t.Errorf("missing %s: rc %d, err %q", c.name, rc, errb.String())
		}
	}
	errb.Reset()
	if rc := run([]string{"-nosuchflag"}, &out, &errb); rc != exitInput {
		t.Errorf("unknown flag: rc %d", rc)
	}
}

func TestModuleFlag(t *testing.T) {
	f := newFixture(t, "100", "", "mode: set\nexample.com/m/a/x.go:1.1,2.2 1 1\n")
	rc, out, errs := f.run("-module", "example.com/m")
	if rc != 0 || !strings.Contains(out, "1/1") {
		t.Fatalf("rc %d, out %q, err %q", rc, out, errs)
	}
}

func TestTruncateNeverRoundsUp(t *testing.T) {
	for in, want := range map[float64]float64{80.39: 80.3, 80.3: 80.3, 99.99: 99.9, 100: 100, 0: 0} {
		if got := truncate1(in); got != want {
			t.Errorf("truncate1(%v) = %v, want %v", in, got, want)
		}
	}
}

// main passes os.Args (after the program name) to run and exits with its code.
func TestMainExitsWithRunsCode(t *testing.T) {
	f := newFixture(t, "100", "", prof("a/x.go 1 1"))
	p := f.write("p", prof("a/x.go 1 0"))
	oldArgs, oldExit := os.Args, exit
	t.Cleanup(func() { os.Args, exit = oldArgs, oldExit })
	var code = -1
	exit = func(c int) { code = c }
	os.Args = []string{"covergate", "-floor", f.write("floor", "100"), "-exclusions", f.write("excl", ""), p}
	main()
	if code != exitBelow {
		t.Fatalf("main exited %d, want %d (0/1 under a floor of 100)", code, exitBelow)
	}
}

// A web/ line in the shared file excludes nothing from the Go profile, not
// even web/embed.go, a Go file under web/: only the web gate applies it.
func TestWebLinesNeverExcludeGo(t *testing.T) {
	rc, out, _ := newFixture(t, "100", "web/ the whole web app\n", prof("web/embed.go 2 0", "a/x.go 2 2")).run()
	if rc != exitBelow || !strings.Contains(out, "2/4") {
		t.Fatalf("rc %d, out %q: web/embed.go must still be measured", rc, out)
	}
}

// A directory exclusion matches a path's start, never its middle:
// internal/store/ leaves cmd/internal/store/ and internal/storetest/ measured.
func TestDirectoryExclusionMatchesFromTheStart(t *testing.T) {
	p := prof("internal/store/a.go 1 0", "cmd/internal/store/b.go 1 1", "internal/storetest/c.go 1 1")
	rc, out, errs := newFixture(t, "100", "internal/store/ helper\n", p).run()
	if rc != 0 || !strings.Contains(out, "2/2") {
		t.Fatalf("rc %d, out %q, err %q: only internal/store/a.go is excluded", rc, out, errs)
	}
}

// A package line in the floor file holds that package to its own floor:
// exact by integer statement counts, and a failure names the uncovered
// blocks.
func TestPackageFloors(t *testing.T) {
	for _, c := range []struct {
		name  string
		floor string
		excl  string
		prof  string
		rc    int
		want  []string
		not   []string
	}{
		{
			name:  "a package at exactly 100 passes",
			floor: "0\ncmd/dispatch 100\n",
			prof:  prof("cmd/dispatch/a.go 4 1"),
			rc:    0,
			want:  []string{"cmd/dispatch", "4/4", "100.0%"},
		},
		{
			name:  "one statement short fails and names the uncovered block",
			floor: "0\ncmd/dispatch 100\n",
			prof:  prof("cmd/dispatch/a.go 445 1", "cmd/dispatch/b.go 1 0"),
			rc:    exitBelow,
			want: []string{
				"FAIL: cmd/dispatch 445/446 (99.8%) is under its floor 100% (",
				"  cmd/dispatch/b.go:2.1,9.2 (1 statement)",
			},
		},
		{
			name:  "the printed percentage is not what is compared",
			floor: "0\ncmd/dispatch 90\n",
			prof:  prof("cmd/dispatch/a.go 2249 1", "cmd/dispatch/b.go 251 0"),
			rc:    exitBelow,
			want:  []string{"(90.0%) is under its floor 90%"},
		},
		{
			name:  "at its floor exactly passes",
			floor: "0\ncmd/dispatch 90\n",
			prof:  prof("cmd/dispatch/a.go 900 1", "cmd/dispatch/b.go 100 0"),
			rc:    0,
			want:  []string{"900/1000", "90.0%"},
		},
		{
			// The total and a package both exactly at 86.4: 324 of 375
			// statements. Comparing floor*total in float64 rounds it to
			// 32400.000000000004 and fails a value exactly at its floor;
			// the integer comparison passes it.
			name:  "the total and a package exactly at 86.4 pass",
			floor: "86.4\npkg 86.4\n",
			prof:  prof("pkg/a.go 324 1", "pkg/b.go 51 0"),
			rc:    0,
			want:  []string{"324/375", "ok: total 86.4%, floor 86.4%"},
			not:   []string{"FAIL"},
		},
		{
			name:  "two packages under are both reported",
			floor: "0\ncmd/a 100\ncmd/b 100\n",
			prof:  prof("cmd/a/x.go 1 0", "cmd/b/y.go 1 0"),
			rc:    exitBelow,
			want:  []string{"FAIL: cmd/a 0/1", "FAIL: cmd/b 0/1"},
		},
		{
			name:  "the total passing but a package failing is exit 1",
			floor: "0\ncmd/a 100\n",
			prof:  prof("cmd/a/x.go 1 0", "cmd/b/y.go 1 1"),
			rc:    exitBelow,
			want:  []string{"ok: total 50.0%", "FAIL: cmd/a 0/1"},
		},
		{
			name:  "the total failing but the package passing is exit 1",
			floor: "90\ncmd/a 100\n",
			prof:  prof("cmd/a/x.go 1 1", "cmd/b/y.go 1 0"),
			rc:    exitBelow,
			want:  []string{"FAIL: total 50.0% is under the floor 90%"},
			not:   []string{"FAIL: cmd/a"},
		},
		{
			name:  "an excluded file is not in its package total",
			floor: "0\ncmd/a 100\n",
			excl:  "cmd/a/x.go generated\n",
			prof:  prof("cmd/a/x.go 3 0", "cmd/a/y.go 1 1"),
			rc:    0,
			want:  []string{"1/1"},
		},
		{
			name:  "the hint names a package over its floor",
			floor: "0\ncmd/a 90\n",
			prof:  prof("cmd/a/x.go 19 1", "cmd/a/y.go 1 0"),
			rc:    0,
			want:  []string{"the cmd/a floor can rise to 95.0"},
		},
		{
			name:  "an uncovered block of several statements is plural",
			floor: "0\ncmd/a 100\n",
			prof:  prof("cmd/a/x.go 2 0"),
			rc:    exitBelow,
			want:  []string{"  cmd/a/x.go:1.1,9.2 (2 statements)"},
		},
		{
			// Three uncovered blocks in one package: sorted by file, then
			// by span, so the author reads them in source order.
			name:  "uncovered blocks are listed sorted",
			floor: "0\ncmd/a 100\n",
			prof:  prof("cmd/a/y.go 1 0", "cmd/a/x.go 1 0", "cmd/a/x.go 1 0"),
			rc:    exitBelow,
			want:  []string{"  cmd/a/x.go:2.1,9.2 (1 statement)\n  cmd/a/x.go:3.1,9.2 (1 statement)\n  cmd/a/y.go:1.1,9.2 (1 statement)"},
		},
		{
			name:  "no package hint inside 0.1 of the floor",
			floor: "0\ncmd/a 94.95\n",
			prof:  prof("cmd/a/x.go 19 1", "cmd/a/y.go 1 0"),
			rc:    0,
			not:   []string{"the cmd/a floor can rise"},
		},
		{
			// 2 of 4 statements covered: 50.0%, and 2 covered statements.
			name:  "a package exactly at its minimum passes",
			floor: "0\ncmd/a 50 2\n",
			prof:  prof("cmd/a/x.go 2 1", "cmd/a/y.go 2 0"),
			rc:    0,
			want:  []string{"2/4", "ok: total 50.0%"},
			not:   []string{"FAIL"},
		},
		{
			// The percentage passes; the count does not. This is the case a
			// floor alone cannot see: the package kept its rate by
			// shrinking.
			name:  "under its minimum alone fails and names only the minimum",
			floor: "0\ncmd/a 50 3\n",
			prof:  prof("cmd/a/x.go 2 1", "cmd/a/y.go 2 0"),
			rc:    exitBelow,
			want:  []string{"FAIL: cmd/a 2/4 (50.0%) is under its minimum of 3 covered statements ("},
			not:   []string{"is under its floor"},
		},
		{
			// A package cut from 3 statements to 2 covered ones is 100% and
			// would pass any floor; the minimum is what refuses it.
			name:  "a package at 100% is still under its minimum",
			floor: "0\ncmd/a 80 3\n",
			prof:  prof("cmd/a/x.go 2 1"),
			rc:    exitBelow,
			want:  []string{"FAIL: cmd/a 2/2 (100.0%) is under its minimum of 3 covered statements ("},
		},
		{
			name:  "both requirements missed are named on one line",
			floor: "0\ncmd/a 90 3\n",
			prof:  prof("cmd/a/x.go 2 1", "cmd/a/y.go 2 0"),
			rc:    exitBelow,
			want: []string{
				"FAIL: cmd/a 2/4 (50.0%) is under its floor 90% and its minimum of 3 covered statements (",
				"  cmd/a/y.go:2.1,9.2 (2 statements)",
			},
		},
		{
			// The minimum is a count, not a rate: a growing package keeps it
			// satisfied while the percentage floor does the failing.
			name:  "a package over its minimum but under its floor",
			floor: "0\ncmd/a 90 2\n",
			prof:  prof("cmd/a/x.go 2 1", "cmd/a/y.go 8 0"),
			rc:    exitBelow,
			want:  []string{"FAIL: cmd/a 2/10 (20.0%) is under its floor 90% ("},
			not:   []string{"minimum"},
		},
	} {
		rc, out, errs := newFixture(t, c.floor, c.excl, c.prof).run()
		if rc != c.rc {
			t.Errorf("%s: rc %d; want %d (out %q, err %q)", c.name, rc, c.rc, out, errs)
		}
		got := out
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: output lacks %q:\n%s", c.name, w, got)
			}
		}
		for _, n := range c.not {
			if strings.Contains(got, n) {
				t.Errorf("%s: output has %q, it must not:\n%s", c.name, n, got)
			}
		}
	}
}

// A floor line that would pass without measuring anything is refused as bad
// input (exit 2), never ignored.
func TestFloorFileRefusals(t *testing.T) {
	p := prof("cmd/dispatch/a.go 1 1", "e/y.go 0 0")
	for _, c := range []struct {
		name, floor, want string
	}{
		{"a package the profiles do not measure", "0\ncmd/nope 90\n", `names "cmd/nope", which is not a package with statements`},
		{"a package with no statements", "0\ne 100\n", `names "e", which is not a package with statements`},
		{"a package listed twice", "0\ncmd/dispatch 90\ncmd/dispatch 95\n", "cmd/dispatch is listed twice"},
		{"NaN for a package", "0\ncmd/dispatch NaN\n", "cmd/dispatch's floor is a percentage from 0 to 100"},
		{"over 100 for a package", "0\ncmd/dispatch 100.1\n", "cmd/dispatch's floor is a percentage from 0 to 100"},
		{"negative for a package", "0\ncmd/dispatch -1\n", "cmd/dispatch's floor is a percentage from 0 to 100"},
		{"one field", "0\ncmd/dispatch\n", `a package floor is "<package> <percent>"`},
		{"four fields", "0\ncmd/dispatch 90 3 5\n", `a package floor is "<package> <percent>"`},
		{"a minimum of 0", "0\ncmd/dispatch 90 0\n", `cmd/dispatch's minimum is a whole number of covered statements, 1 or more; got "0"`},
		{"a negative minimum", "0\ncmd/dispatch 90 -3\n", `cmd/dispatch's minimum is a whole number of covered statements, 1 or more; got "-3"`},
		{"a fractional minimum", "0\ncmd/dispatch 90 3.5\n", `cmd/dispatch's minimum is a whole number of covered statements, 1 or more; got "3.5"`},
		{"a minimum that is a word", "0\ncmd/dispatch 90 extra\n", `cmd/dispatch's minimum is a whole number of covered statements, 1 or more; got "extra"`},
		{"a minimum on a package with no statements", "0\ne 90 3\n", `names "e", which is not a package with statements`},
		{"a package line before the total", "cmd/dispatch 90\n0\n", "the total comes first"},
		{"empty file", "", "the floor is a percentage from 0 to 100, got nothing"},
	} {
		rc, out, errs := newFixture(t, c.floor, "", p).run()
		if rc != exitInput || !strings.Contains(errs, c.want) {
			t.Errorf("%s: rc %d, err %q; want rc %d with %q (out %q)", c.name, rc, errs, exitInput, c.want, out)
		}
	}
}

// Comments and blank lines are skipped anywhere in the floor file.
func TestFloorFileCommentsAndBlanks(t *testing.T) {
	rc, out, errs := newFixture(t, "# the total\n\n0\n# packages\ncmd/dispatch 100\n", "", prof("cmd/dispatch/a.go 1 1")).run()
	if rc != 0 || !strings.Contains(out, "1/1") {
		t.Fatalf("rc %d, out %q, err %q", rc, out, errs)
	}
}

// The floor file tolerates what an editor or a checkout leaves behind: a
// comment after the last package line, padding around either field, and CRLF
// line endings.
func TestFloorFileTolerances(t *testing.T) {
	for _, c := range []struct{ name, floor string }{
		{"a comment after the last package line", "0\ncmd/dispatch 100\n# the end\n"},
		{"spaces and tabs around both fields", "0\n \tcmd/dispatch\t 100 \t\n"},
		{"spaces and tabs around all three fields", "0\n \tcmd/dispatch\t 100 \t 1 \n"},
		{"CRLF line endings", "0\r\ncmd/dispatch 100\r\n"},
	} {
		rc, out, errs := newFixture(t, c.floor, "", prof("cmd/dispatch/a.go 1 1")).run()
		if rc != 0 || !strings.Contains(out, "1/1") {
			t.Errorf("%s: rc %d, out %q, err %q; want rc 0 with 1/1", c.name, rc, out, errs)
		}
	}
}

// The repo's own floor file is pinned here, not just parsed: every unit the
// CLI compiles is listed, each line carries a minimum as well as a floor,
// and the values are the low measured in the go job, truncated to a tenth.
// A floor edited in a PR has to edit this table too, so the population
// cannot quietly fall back to a total-only gate, and a minimum cannot be
// dropped one line at a time.
//
// internal/agentclient is the one line above its three-head low: 53, 53, 65 of
// 65 is the arms test landing on the third head, and 65/65 is exact, so the
// floor is 100 with a minimum of 65. internal/bus and internal/vbcdx sit at
// this head's exact measurement because the arms merge moved their
// denominators: bus grew by one statement and vbcdx shrank by two when a dead
// arm was deleted. The total stays below its measurement until a later
// change arms it.
func TestFloorFilePinsEveryInScopePackage(t *testing.T) {
	total, pkgs, err := readFloor("../coverage-floor")
	if err != nil {
		t.Fatalf("ci/coverage-floor: %v", err)
	}
	if want := int64(95000); total != want {
		t.Errorf("the total is %g%%, want %g%%", pct(total), pct(want))
	}
	want := map[string]pkgFloor{
		"cmd/dispatch":         {percent: 99500, min: 440},
		"internal/agentauth":   {percent: 100000, min: 75},
		"internal/agentclient": {percent: 100000, min: 65},
		"internal/auth":        {percent: 99200, min: 249},
		"internal/bus":         {percent: 100000, min: 42},
		"internal/config":      {percent: 100000, min: 125},
		"internal/messaging":   {percent: 99600, min: 284},
		"internal/seed":        {percent: 100000, min: 10},
		"internal/server":      {percent: 92800, min: 2031},
		"internal/store":       {percent: 94400, min: 1909},
		"internal/vbcdx":       {percent: 100000, min: 228},
		// The console's embed package is the closure's one non-CLI unit: the
		// glue that embeds the built console assets. It is floored at its
		// measured low, not at 100, because one statement is uncovered in
		// every run: the panic after fs.Sub, which the embed directive is
		// why no test can reach.
		"web": {percent: 75000, min: 3},
	}
	if len(pkgs) != len(want) {
		t.Errorf("ci/coverage-floor holds %d packages, want the %d the CLI compiles: %v", len(pkgs), len(want), sortedKeys(pkgs))
	}
	for pkg, w := range want {
		got, ok := pkgs[pkg]
		if !ok {
			t.Errorf("ci/coverage-floor has no line for %s", pkg)
			continue
		}
		if got != w {
			t.Errorf("ci/coverage-floor: %s is %g%% with a minimum of %d, want %g%% with a minimum of %d", pkg, pct(got.percent), got.min, pct(w.percent), w.min)
		}
	}
	for pkg, got := range pkgs {
		if _, ok := want[pkg]; !ok {
			t.Errorf("ci/coverage-floor lists %s, which is not a unit the CLI compiles; out-of-scope code is measured, not floored", pkg)
		}
		if got.min == 0 {
			t.Errorf("ci/coverage-floor: %s has no minimum; a percentage alone lets a shrinking package pass", pkg)
		}
	}
}

// TestEveryCompiledPackageIsClassified asks the toolchain, not a table: every
// module-local package in `go list -deps` of the dispatch command must be
// either floored in ci/coverage-floor or fully excluded in
// ci/coverage-exclusions. A package added to the command's closure in a later
// PR therefore fails here until someone classifies it, instead of quietly
// joining the tree unfenced or silently leaving the measured population.
//
// The reverse direction — a floored package that the command does not
// compile — is TestFloorFilePinsEveryInScopePackage's, against its pinned
// table. A web/ exclusion cannot classify a package here: every web/ line
// belongs to the web gate (readExclusions), so it excludes nothing from the
// Go profile and a package relying on one would still be unclassified.
func TestEveryCompiledPackageIsClassified(t *testing.T) {
	root := filepath.Join("..", "..")
	cmd := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", mod+"/cmd/dispatch")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("go list -deps %s/cmd/dispatch: %v: %s", mod, err, stderr)
	}
	_, pkgs, err := readFloor("../coverage-floor")
	if err != nil {
		t.Fatalf("ci/coverage-floor: %v", err)
	}
	excl, err := readExclusions("../coverage-exclusions")
	if err != nil {
		t.Fatalf("ci/coverage-exclusions: %v", err)
	}
	// A directory exclusion fully classifies every package under it; a
	// file exclusion classifies a part of a package, not the package.
	fullyExcluded := func(pkg string) bool {
		for _, e := range excl {
			if !e.web && strings.HasSuffix(e.path, "/") && strings.HasPrefix(pkg+"/", e.path) {
				return true
			}
		}
		return false
	}
	var compiled []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if pkg := strings.TrimSpace(line); pkg != "" && strings.HasPrefix(pkg, mod) {
			compiled = append(compiled, pkg)
		}
	}
	// A silent empty answer (a broken toolchain, a wrong path) would make the
	// loop below pass while checking nothing.
	if len(compiled) < 10 {
		t.Fatalf("go list -deps %s/cmd/dispatch reported %d module-local packages (%v); want the command's whole closure", mod, len(compiled), compiled)
	}
	sort.Strings(compiled)
	for _, pkg := range compiled {
		rel := strings.TrimPrefix(pkg, mod+"/")
		if rel == mod {
			rel = ""
		}
		if _, ok := pkgs[rel]; ok {
			continue
		}
		if fullyExcluded(rel) {
			continue
		}
		t.Errorf("%s compiles %s, which is in neither ci/coverage-floor nor a directory entry of ci/coverage-exclusions: classify it", mod+"/cmd/dispatch", rel)
	}
}
