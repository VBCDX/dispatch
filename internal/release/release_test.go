package release

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/blake2b"
)

func TestSemverIsTheInstallersRule(t *testing.T) {
	for _, ok := range []string{"0.1.0", "1.2.3", "10.20.30", "1.2.3-rc.1", "1.0.0-alpha.0.beta", "2.0.0+build.7", "1.0.0-x-y", "0.1.0-dev.1"} {
		if !IsSemver(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "1.0", "1.2.3.4", "01.0.0", "1.01.0", "1.0.0-", "1.0.0-01", "1.0.0-..", "1.0.0/x", "../../etc", "v1.0.0", " 1.0.0", "1.0.0+", "1.0.0-a_b", "1.0.0\n"} {
		if IsSemver(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPlatformsAreTheInstallersHostPlatformIDs(t *testing.T) {
	var ids []string
	for _, p := range Platforms() {
		ids = append(ids, p.ID+"="+p.Build.Dir+"/"+p.Libc)
	}
	want := "linux-x64-gnu=linux-amd64/glibc linux-x64-musl=linux-amd64/musl linux-arm64-gnu=linux-arm64/glibc linux-arm64-musl=linux-arm64/musl"
	if got := strings.Join(ids, " "); got != want {
		t.Fatalf("platforms %s\nwant %s", got, want)
	}
}

// Real static binaries, built once: the packer checks each one's ELF header.
var (
	binsOnce sync.Once
	bins     map[string][]byte // "linux-amd64", "linux-arm64", "pie" (dynamic)
	binsErr  error
)

func goBuild(dir, out string, env []string, args ...string) error {
	cmd := exec.Command("go", append([]string{"build", "-o", out}, append(args, ".")...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go build %v: %v\n%s", env, err, b)
	}
	return nil
}

func testBinaries(t *testing.T) map[string][]byte {
	t.Helper()
	binsOnce.Do(func() {
		dir, err := os.MkdirTemp("", "releasepack-bins-")
		if err != nil {
			binsErr = err
			return
		}
		defer os.RemoveAll(dir)
		src := "package main\n\nfunc main() { println(\"hi\") }\n"
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644); err != nil {
			binsErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module hi\n\ngo 1.21\n"), 0o644); err != nil {
			binsErr = err
			return
		}
		bins = map[string][]byte{}
		builds := []struct {
			name string
			env  []string
			args []string
		}{
			{"linux-amd64", []string{"CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64"}, nil},
			{"linux-arm64", []string{"CGO_ENABLED=0", "GOOS=linux", "GOARCH=arm64"}, nil},
			// A PIE names the dynamic loader as its interpreter, even with cgo off:
			// a binary that won't run on a host without that loader.
			{"pie", []string{"CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64"}, []string{"-buildmode=pie"}},
		}
		for _, b := range builds {
			out := filepath.Join(dir, b.name)
			if err := goBuild(dir, out, append(b.env, "GOFLAGS="), b.args...); err != nil {
				binsErr = err
				return
			}
			if bins[b.name], err = os.ReadFile(out); err != nil {
				binsErr = err
				return
			}
		}
	})
	if binsErr != nil {
		t.Fatal(binsErr)
	}
	return bins
}

// dist lays out the release job's dist/ with SHA256SUMS, as `sha256sum` prints it.
func dist(t *testing.T, root string) string {
	t.Helper()
	b := testBinaries(t)
	d := filepath.Join(root, "dist")
	var sums strings.Builder
	for _, build := range Builds {
		path := filepath.Join(d, build.Dir, Binary)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b[build.Dir], 0o755); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&sums, "%s  ./%s/%s\n", sha256Hex(b[build.Dir]), build.Dir, Binary)
	}
	if err := os.WriteFile(filepath.Join(d, "SHA256SUMS"), []byte(sums.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return d
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return v
}

func packed(t *testing.T) (root string, copies []string) {
	t.Helper()
	root = t.TempDir()
	copies, err := Pack("0.3.0", dist(t, root), filepath.Join(root, "npm"))
	if err != nil {
		t.Fatal(err)
	}
	return root, copies
}

func TestPackLaysOutTheInstallersContract(t *testing.T) {
	root, copies := packed(t)
	npm := filepath.Join(root, "npm")
	if want := []string{filepath.Join(npm, "checksums.json"), filepath.Join(npm, "@vbcdx/dispatch/checksums.json")}; strings.Join(copies, " ") != strings.Join(want, " ") {
		t.Fatalf("copies %v, want %v", copies, want)
	}
	a, _ := os.ReadFile(copies[0])
	b, _ := os.ReadFile(copies[1])
	if !bytes.Equal(a, b) {
		t.Fatal("the two checksums.json copies differ")
	}
	sums := readJSON(t, copies[0])
	if sums["schema"] != float64(1) || sums["package"] != "@vbcdx/dispatch" || sums["version"] != "0.3.0" {
		t.Fatalf("checksums.json header %v", sums)
	}
	files := sums["files"].(map[string]any)
	var keys []string
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := "@vbcdx/dispatch-linux-arm64-gnu/bin/dispatch @vbcdx/dispatch-linux-arm64-musl/bin/dispatch @vbcdx/dispatch-linux-x64-gnu/bin/dispatch @vbcdx/dispatch-linux-x64-musl/bin/dispatch"
	if strings.Join(keys, " ") != want {
		t.Fatalf("files %v\nwant %s", keys, want)
	}
	bins := testBinaries(t)
	for _, p := range Platforms() {
		key := "@vbcdx/dispatch-" + p.ID + "/bin/dispatch"
		path := filepath.Join(npm, key)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(data, bins[p.Build.Dir]) || files[key] != sha256Hex(data) {
			t.Errorf("%s is not %s's binary with its hash", key, p.Build.Dir)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o755 {
			t.Errorf("%s mode %v, want 0755", key, fi.Mode().Perm())
		}
		m := readJSON(t, filepath.Join(npm, "@vbcdx/dispatch-"+p.ID, "package.json"))
		got := fmt.Sprint(m["name"], m["version"], m["os"], m["cpu"], m["libc"], m["files"], m["license"])
		if w := fmt.Sprint("@vbcdx/dispatch-"+p.ID, "0.3.0", []any{"linux"}, []any{p.Build.CPU}, []any{p.Libc}, []any{"bin/"}, "MIT"); got != w {
			t.Errorf("%s manifest %s, want %s", p.ID, got, w)
		}
		if m["scripts"] != nil || m["bin"] != nil {
			t.Errorf("%s: a platform package has scripts or bin links", p.ID)
		}
	}
	meta := readJSON(t, filepath.Join(npm, "@vbcdx/dispatch/package.json"))
	if meta["name"] != "@vbcdx/dispatch" || meta["version"] != "0.3.0" || meta["scripts"] != nil || meta["bin"] != nil {
		t.Fatalf("meta package %v: want @vbcdx/dispatch 0.3.0 with no scripts and no bin", meta)
	}
	opt := meta["optionalDependencies"].(map[string]any)
	if len(opt) != 4 || opt["@vbcdx/dispatch-linux-arm64-musl"] != "0.3.0" {
		t.Fatalf("optionalDependencies %v", opt)
	}
	if fmt.Sprint(meta["files"]) != "[checksums.json checksums.json.minisig]" {
		t.Fatalf("meta files %v", meta["files"])
	}
}

func TestPackRefusesWhatItCannotPackageFaithfully(t *testing.T) {
	bins := testBinaries(t)
	cases := []struct {
		name, version, want string
		code                int
		edit                func(t *testing.T, root, dist string)
	}{
		{"a version that isn't semver", "v1.0.0", "not a semantic version", ExitUsage, nil},
		{"a path as the version", "../x", "not a semantic version", ExitUsage, nil},
		{"an output that already exists", "0.3.0", "already exists", ExitUsage, func(t *testing.T, root, _ string) {
			os.MkdirAll(filepath.Join(root, "npm"), 0o755)
		}},
		{"no SHA256SUMS", "0.3.0", "SHA256SUMS", ExitIO, func(t *testing.T, _, d string) { os.Remove(filepath.Join(d, "SHA256SUMS")) }},
		{"a binary changed after its checksum", "0.3.0", "does not match SHA256SUMS", ExitInvalid, func(t *testing.T, _, d string) {
			p := filepath.Join(d, "linux-arm64", Binary)
			b, _ := os.ReadFile(p)
			b[len(b)-1] ^= 1
			os.WriteFile(p, b, 0o755)
		}},
		{"a build missing", "0.3.0", "the release packages exactly", ExitInvalid, func(t *testing.T, _, d string) {
			os.RemoveAll(filepath.Join(d, "linux-arm64"))
		}},
		{"an extra build", "0.3.0", "the release packages exactly", ExitInvalid, func(t *testing.T, _, d string) {
			os.MkdirAll(filepath.Join(d, "darwin-arm64"), 0o755)
		}},
		{"an extra SHA256SUMS line", "0.3.0", "lists 3 files", ExitInvalid, func(t *testing.T, _, d string) {
			f, _ := os.OpenFile(filepath.Join(d, "SHA256SUMS"), os.O_APPEND|os.O_WRONLY, 0)
			fmt.Fprintf(f, "%s  ./other\n", strings.Repeat("0", 64))
			f.Close()
		}},
		{"a malformed SHA256SUMS line", "0.3.0", "malformed line", ExitInvalid, func(t *testing.T, _, d string) {
			os.WriteFile(filepath.Join(d, "SHA256SUMS"), []byte("abc ./linux-amd64/dispatch\n"), 0o644)
		}},
		{"a short hash in SHA256SUMS", "0.3.0", "malformed line", ExitInvalid, func(t *testing.T, _, d string) {
			os.WriteFile(filepath.Join(d, "SHA256SUMS"), []byte("abc  ./linux-amd64/dispatch\nabc  ./linux-arm64/dispatch\n"), 0o644)
		}},
		{"an arm64 binary under amd64", "0.3.0", "is built for EM_AARCH64, want EM_X86_64", ExitInvalid, func(t *testing.T, _, d string) {
			swap(t, d, "linux-amd64", bins["linux-arm64"])
		}},
		{"a dynamically linked binary", "0.3.0", "dynamically linked", ExitInvalid, func(t *testing.T, _, d string) {
			swap(t, d, "linux-amd64", bins["pie"])
		}},
		{"a binary that isn't ELF", "0.3.0", "is not an ELF file", ExitInvalid, func(t *testing.T, _, d string) {
			swap(t, d, "linux-amd64", []byte("#!/bin/sh\necho hi\n"))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			d := dist(t, root)
			if c.edit != nil {
				c.edit(t, root, d)
			}
			_, err := Pack(c.version, d, filepath.Join(root, "npm"))
			var e *Error
			if !errors.As(err, &e) || e.Code != c.code || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v; want exit %d containing %q", err, c.code, c.want)
			}
			// A refusal (other than "already exists") leaves nothing half-written.
			if c.want != "already exists" {
				if _, err := os.Lstat(filepath.Join(root, "npm")); !os.IsNotExist(err) {
					t.Fatalf("a refused pack left %s/npm behind", root)
				}
			}
		})
	}
}

// swap replaces dist/<dir>/dispatch with data and fixes SHA256SUMS to match,
// so only the ELF check can refuse it.
func swap(t *testing.T, d, dir string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(d, dir, Binary), data, 0o755); err != nil {
		t.Fatal(err)
	}
	var sums strings.Builder
	for _, b := range Builds {
		bin, _ := os.ReadFile(filepath.Join(d, b.Dir, Binary))
		fmt.Fprintf(&sums, "%s  ./%s/%s\n", sha256Hex(bin), b.Dir, Binary)
	}
	os.WriteFile(filepath.Join(d, "SHA256SUMS"), []byte(sums.String()), 0o644)
}

// keyFile encodes key as an unencrypted minisign secret key file. zeroChk
// writes the all-zero checksum the reference `minisign -G -W` writes.
func keyFile(key SecretKey, zeroChk bool, edit func([]byte)) []byte {
	raw := make([]byte, secretKeyLen)
	copy(raw, "Ed")
	copy(raw[4:], "B2")
	copy(raw[skKeyID:], key.ID[:])
	copy(raw[skKey:], key.Key)
	if !zeroChk {
		h, _ := blake2b.New256(nil)
		h.Write(raw[:2])
		h.Write(raw[skKeyID:skChk])
		copy(raw[skChk:], h.Sum(nil))
	}
	if edit != nil {
		edit(raw)
	}
	return []byte("untrusted comment: minisign secret key\n" + base64.StdEncoding.EncodeToString(raw) + "\n")
}

func newKey(t *testing.T) SecretKey {
	t.Helper()
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// verify is the installer's check (src/service/minisign.js), in Go: a
// prehashed signature by pub over data, and the global signature over the
// trusted comment. It returns the trusted comment.
func verify(t *testing.T, data []byte, sigText string, pub PublicKey) string {
	t.Helper()
	lines := strings.Split(sigText, "\n")
	if len(lines) != 5 || lines[4] != "" || !strings.HasPrefix(lines[0], "untrusted comment: ") || !strings.HasPrefix(lines[2], "trusted comment: ") {
		t.Fatalf("signature file shape: %q", sigText)
	}
	sig, err := base64.StdEncoding.DecodeString(lines[1])
	if err != nil || len(sig) != 74 || string(sig[:2]) != "ED" || !bytes.Equal(sig[2:10], pub.ID[:]) {
		t.Fatalf("signature line: %v, %d bytes", err, len(sig))
	}
	hash := blake2b.Sum512(data)
	if !ed25519.Verify(pub.Key, hash[:], sig[10:]) {
		t.Fatal("the signature does not verify over BLAKE2b-512(file)")
	}
	tc := strings.TrimPrefix(lines[2], "trusted comment: ")
	global, _ := base64.StdEncoding.DecodeString(lines[3])
	if !ed25519.Verify(pub.Key, append(bytes.Clone(sig[10:]), tc...), global) {
		t.Fatal("the global signature does not verify")
	}
	return tc
}

func TestSignWritesAPrehashedSignatureThePinnedKeyVerifiesBesideEachCopy(t *testing.T) {
	for _, zero := range []bool{false, true} {
		t.Run(fmt.Sprintf("zero checksum %v", zero), func(t *testing.T) {
			_, copies := packed(t)
			k := newKey(t)
			key, err := ParseKeyInput(append([]byte("\n"), keyFile(k, zero, nil)...))
			if err != nil {
				t.Fatal(err)
			}
			pinned, err := ParsePublicKey("untrusted comment: minisign public key\n" + k.Public().String() + "\n")
			if err != nil {
				t.Fatal(err)
			}
			comment, err := SignRelease(copies, key, pinned)
			if err != nil {
				t.Fatal(err)
			}
			if comment != "vbcdx-release @vbcdx/dispatch 0.3.0" {
				t.Fatalf("trusted comment %q", comment)
			}
			data, _ := os.ReadFile(copies[0])
			var first string
			for i, c := range copies {
				s, err := os.ReadFile(c + ".minisig")
				if err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					first = string(s)
				} else if string(s) != first {
					t.Fatal("the two signatures differ")
				}
				if tc := verify(t, data, string(s), pinned); tc != comment {
					t.Fatalf("signed trusted comment %q", tc)
				}
				if !strings.HasPrefix(string(s), "untrusted comment: "+ReleaseUntrustedComment+"\n") {
					t.Fatalf("untrusted comment: %q", strings.SplitN(string(s), "\n", 2)[0])
				}
			}
		})
	}
}

func TestSignRefusesAKeyOtherThanThePinnedOneAndNeverEchoesTheSecret(t *testing.T) {
	_, copies := packed(t)
	k, other := newKey(t), newKey(t)
	file := keyFile(k, false, nil)
	secretLine := strings.Split(string(file), "\n")[1]
	key, err := ParseKeyInput(append([]byte("\n"), file...))
	if err != nil {
		t.Fatal(err)
	}
	// Another key, and the same key bytes under another key id.
	sameKeyOtherID := k.Public()
	sameKeyOtherID.ID[0] ^= 0xff
	otherKeySameID := other.Public()
	otherKeySameID.ID = k.ID
	for _, pinned := range []PublicKey{other.Public(), sameKeyOtherID, otherKeySameID} {
		_, err := SignRelease(copies, key, pinned)
		if err == nil || !strings.Contains(err.Error(), "does not match the pinned public key") {
			t.Fatalf("err = %v", err)
		}
		if _, statErr := os.Stat(copies[0] + ".minisig"); !os.IsNotExist(statErr) {
			t.Fatal("a refused key wrote a signature")
		}
	}
	// Each case is refused by its own check (the message says which), so no
	// other check can stand in for a removed one.
	generic := "could not be read"
	bad := []struct {
		name, want string
		in         []byte
	}{
		{"a password line", "a password was given", append([]byte("hunter2\n"), file...)},
		{"no key after the password", "stdin must be", []byte("\n")},
		{"no newline at all", "stdin must be", file[:10]},
		{"a password-protected key", "password-protected", append([]byte("\n"), keyFile(k, false, func(r []byte) { r[2], r[3] = 'S', 'c' })...)},
		{"a wrong checksum", generic, append([]byte("\n"), keyFile(k, false, func(r []byte) { r[skChk] ^= 1 })...)},
		{"a public half not its seed", generic, append([]byte("\n"), keyFile(k, true, func(r []byte) { r[skChk-1] ^= 1 })...)},
		{"another signature algorithm", generic, append([]byte("\n"), keyFile(k, true, func(r []byte) { r[0] = 'X' })...)},
		{"another checksum algorithm", generic, append([]byte("\n"), keyFile(k, true, func(r []byte) { r[4] = 'X' })...)},
		{"no untrusted comment line", generic, append([]byte("\n"), []byte(secretLine+"\n")...)},
		{"another first line", generic, append([]byte("\nnot a comment\n"), []byte(secretLine+"\n")...)},
		{"too long", "over 16384 bytes", append(append([]byte("\n"), file...), bytes.Repeat([]byte(" "), KeyInputMax)...)},
	}
	for _, c := range bad {
		_, err := ParseKeyInput(c.in)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
			continue
		}
		if strings.Contains(err.Error(), secretLine[:20]) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error echoes the input: %v", c.name, err)
		}
	}
	// The key itself parses: each case above is one edit away from a good key.
	if _, err := ParseKeyInput(append([]byte("\n"), keyFile(k, true, nil)...)); err != nil {
		t.Fatalf("the unedited key: %v", err)
	}
	if _, err := ParseKeyInput(append(append([]byte("\n"), file...), bytes.Repeat([]byte(" "), KeyInputMax-len(file)-1)...)); err != nil {
		t.Fatalf("a key padded to exactly %d bytes: %v", KeyInputMax, err)
	}
}

func TestSignRefusesDifferingCopiesAndAChecksumsFileOutsideTheContract(t *testing.T) {
	k := newKey(t)
	pinned := k.Public()
	// real is a files entry that is right (the packed binary and its hash), so a
	// case is refused by the one check it targets, not by a missing file.
	real := func(c []string) string {
		key := "@vbcdx/dispatch-linux-x64-gnu/bin/dispatch"
		b, _ := os.ReadFile(filepath.Join(filepath.Dir(c[0]), key))
		return fmt.Sprintf("%q:%q", key, sha256Hex(b))
	}
	doc := func(header, files string) func([]string) {
		return func(c []string) {
			text := "{" + header + `,"files":{` + strings.ReplaceAll(files, "REAL", real(c)) + "}}"
			for _, f := range c {
				os.WriteFile(f, []byte(text), 0o644)
			}
		}
	}
	good := `"schema":1,"package":"@vbcdx/dispatch","version":"0.3.0"`
	for _, c := range []struct {
		name, want string
		edit       func([]string)
	}{
		{"differing copies", "differs from", func(c []string) { os.WriteFile(c[1], []byte("{}\n"), 0o644) }},
		{"a binary changed after packing", "does not match checksums.json", func(c []string) {
			p := filepath.Join(filepath.Dir(c[0]), "@vbcdx/dispatch-linux-x64-musl/bin/dispatch")
			os.WriteFile(p, []byte("swapped after pack"), 0o755)
		}},
		{"schema 2", "schema 1", doc(`"schema":2,"package":"@vbcdx/dispatch","version":"0.3.0"`, "REAL")},
		{"schema as a string", "schema 1", doc(`"schema":"1","package":"@vbcdx/dispatch","version":"0.3.0"`, "REAL")},
		{"another package", "schema 1", doc(`"schema":1,"package":"@vbcdx/sidecar","version":"0.3.0"`, "REAL")},
		{"a path as version", "schema 1", doc(`"schema":1,"package":"@vbcdx/dispatch","version":"../x"`, "REAL")},
		{"a version array", "schema 1", doc(`"schema":1,"package":"@vbcdx/dispatch","version":["0.3.0"]`, "REAL")},
		{"not JSON", "not JSON", both(`schema 1`)},
		{"no files", "lists no files", doc(good, "")},
		{"a file outside the platform packages", "outside", doc(good, `REAL,"other/bin/dispatch":"00"`)},
		{"a traversing key", "outside", doc(good, `REAL,"@vbcdx/dispatch-x/../../../etc/passwd":"00"`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, copies := packed(t)
			c.edit(copies)
			if _, err := SignRelease(copies, k, pinned); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("sign: err = %v, want %q", err, c.want)
			}
			if _, err := ContractSign(copies); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("contract-sign: err = %v, want %q", err, c.want)
			}
			for _, f := range copies {
				if _, err := os.Stat(f + ".minisig"); !os.IsNotExist(err) {
					t.Fatal("a refusal wrote a signature")
				}
			}
		})
	}
	// The same doc with only REAL signs: each case above is one edit from it.
	_, copies := packed(t)
	doc(good, "REAL")(copies)
	if _, err := SignRelease(copies, k, pinned); err != nil {
		t.Fatalf("the unedited doc: %v", err)
	}
}

func both(text string) func([]string) {
	return func(c []string) {
		for _, f := range c {
			os.WriteFile(f, []byte(text), 0o644)
		}
	}
}

func TestContractSignUsesAFreshThrowawayKeyTheReturnedPublicKeyVerifies(t *testing.T) {
	_, copies := packed(t)
	line, err := ContractSign(copies)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ParsePublicKey(line)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(copies[0])
	s, _ := os.ReadFile(copies[1] + ".minisig")
	if tc := verify(t, data, string(s), pub); tc != "vbcdx-release @vbcdx/dispatch 0.3.0" {
		t.Fatalf("trusted comment %q", tc)
	}
	if !strings.HasPrefix(string(s), "untrusted comment: "+ContractUntrustedComment+"\n") {
		t.Fatal("a contract signature must say it is not a release signature")
	}
	line2, err := ContractSign(copies)
	if err != nil || line2 == line {
		t.Fatalf("a second contract-sign reused the key (err %v)", err)
	}
}

func TestSignRefusesAMultiLineComment(t *testing.T) {
	k := newKey(t)
	for _, c := range [][2]string{{"a\nb", "t"}, {"u", "vbcdx-release x\ntrusted comment: forged"}, {"u", "a\rb"}} {
		if _, err := Sign(k, []byte("data"), c[0], c[1]); err == nil {
			t.Errorf("comments %q signed", c)
		}
	}
}

func TestPublicKeyParsing(t *testing.T) {
	k := newKey(t)
	for _, text := range []string{k.Public().String(), "untrusted comment: x\n" + k.Public().String() + "\n"} {
		p, err := ParsePublicKey(text)
		if err != nil || p.String() != k.Public().String() {
			t.Fatalf("%q: %v", text, err)
		}
	}
	raw, _ := base64.StdEncoding.DecodeString(k.Public().String())
	raw[1] = 'X'
	for _, bad := range []string{"", "not base64!", base64.StdEncoding.EncodeToString(raw), base64.StdEncoding.EncodeToString(raw[:41])} {
		if _, err := ParsePublicKey(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCheckBinaryOnTheHostsOwnToolchain(t *testing.T) {
	// The test binaries really are what CheckBinary says (a guard on the fixture).
	b := testBinaries(t)
	dir := t.TempDir()
	for name, build := range map[string]Build{"linux-amd64": Builds[0], "linux-arm64": Builds[1]} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, b[name], 0o755)
		if err := CheckBinary(p, build); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if runtime.GOOS != "linux" {
		t.Log("not on linux: the fixture binaries are still linux ELF files")
	}
}
