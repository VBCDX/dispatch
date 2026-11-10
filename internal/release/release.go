// Package release packs the Dispatch server's npm release in the layout the
// service installer verifies (VBCDX/vbcdx src/service/artifact.js), the same
// contract vbcdx-core's `cargo xtask pack-npm` writes for the sidecar:
//
//	OUT/checksums.json(.minisig)                     what the installer verifies
//	OUT/@vbcdx/dispatch/                             the meta package (same checksums.json)
//	OUT/@vbcdx/dispatch-<platform>/bin/dispatch      one package per platform
//
// checksums.json is {"schema":1,"package","version","files"}, with files keyed
// "@vbcdx/dispatch-<platform>/bin/dispatch", and its minisign signature is
// prehashed with the trusted comment exactly "vbcdx-release @vbcdx/dispatch <version>".
//
// The platform ids are the installer's hostPlatform(): linux-<cpu>-<gnu|musl>.
// Dispatch is one static Go binary (CGO_ENABLED=0), so the gnu and musl
// packages of a CPU carry the same bytes.
package release

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Package is the meta package's name.
const Package = "@vbcdx/dispatch"

// Binary is the one binary each platform package carries.
const Binary = "dispatch"

// A Build is one GOOS/GOARCH the release job builds, under DIST/<Dir>/dispatch.
type Build struct {
	Dir     string // dist/<Dir>/dispatch, e.g. linux-amd64
	CPU     string // the installer's and npm's cpu, e.g. x64
	Machine elf.Machine
}

// Builds are the release's builds, in packing order.
var Builds = []Build{
	{Dir: "linux-amd64", CPU: "x64", Machine: elf.EM_X86_64},
	{Dir: "linux-arm64", CPU: "arm64", Machine: elf.EM_AARCH64},
}

// libcs are the installer's libc suffixes and npm's libc values.
var libcs = []struct{ suffix, npm string }{{"gnu", "glibc"}, {"musl", "musl"}}

// A Platform is one platform package.
type Platform struct {
	ID    string // linux-x64-gnu
	Build Build
	Libc  string // npm's libc field
}

// Platforms lists every platform package, in publishing order.
func Platforms() []Platform {
	var out []Platform
	for _, b := range Builds {
		for _, l := range libcs {
			out = append(out, Platform{ID: "linux-" + b.CPU + "-" + l.suffix, Build: b, Libc: l.npm})
		}
	}
	return out
}

// Exit codes, as in vbcdx-core's xtask: usage 2, I/O 4, inputs disagree 5.
const (
	ExitUsage   = 2
	ExitIO      = 4
	ExitInvalid = 5
)

// Error carries its exit code.
type Error struct {
	Code int
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func usageErr(f string, a ...any) error   { return &Error{ExitUsage, fmt.Sprintf(f, a...)} }
func ioErr(f string, a ...any) error      { return &Error{ExitIO, fmt.Sprintf(f, a...)} }
func invalidErr(f string, a ...any) error { return &Error{ExitInvalid, fmt.Sprintf(f, a...)} }

// The installer's SEMVER (src/service/artifact.js) and vbcdx-core's is_semver.
var semver = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)` +
	`(-(0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*)?` +
	`(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

// IsSemver reports whether v is a Semantic Versioning 2.0.0 version.
func IsSemver(v string) bool { return semver.MatchString(v) }

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// readSums reads DIST/SHA256SUMS ("<hash>  ./<dir>/dispatch" lines, as
// `sha256sum` prints them for `find .`).
func readSums(dist string) (map[string]string, error) {
	path := filepath.Join(dist, "SHA256SUMS")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, ioErr("pack: reading %s: %v", path, err)
	}
	sums := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		hash, name, ok := strings.Cut(line, "  ")
		if !ok || len(hash) != 64 {
			return nil, invalidErr("pack: %s has a malformed line", path)
		}
		sums[strings.TrimPrefix(name, "./")] = hash
	}
	return sums, nil
}

// encode is the JSON every manifest is written as: two-space indent, a final newline.
func encode(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		panic(err) // only maps, strings and slices are encoded
	}
	return buf.Bytes()
}

func write(path string, data []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return ioErr("pack: %v", err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		return ioErr("pack: %v", err)
	}
	return nil
}

// CheckBinary refuses a binary that isn't a static ELF executable for b's
// machine: a dynamically linked build would fail on a host without its libc,
// and a wrong-arch one would be published under the wrong cpu.
func CheckBinary(path string, b Build) error {
	f, err := elf.Open(path)
	if err != nil {
		return invalidErr("%s is not an ELF file: %v", path, err)
	}
	defer f.Close()
	if f.Machine != b.Machine {
		return invalidErr("%s is built for %s, want %s", path, f.Machine, b.Machine)
	}
	// A dynamically linked executable names its loader (PT_INTERP).
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return invalidErr("%s is dynamically linked (it names an interpreter); build with CGO_ENABLED=0", path)
		}
	}
	return nil
}

// Pack writes the meta package and one package per platform under out, from
// dist/<build>/dispatch, and returns the two checksums.json copies (the
// root's first), byte-identical.
func Pack(version, dist, out string) ([]string, error) {
	if !IsSemver(version) {
		return nil, usageErr("pack: not a semantic version (x.y.z): %s", version)
	}
	if _, err := os.Lstat(out); err == nil {
		return nil, usageErr("pack: %s already exists; pack into a new directory", out)
	}
	sums, err := readSums(dist)
	if err != nil {
		return nil, err
	}
	// Every build in dist is one the release packages, and the reverse: nothing
	// is dropped from the release, or published without its binary.
	entries, err := os.ReadDir(dist)
	if err != nil {
		return nil, ioErr("pack: %v", err)
	}
	var built, known []string
	for _, e := range entries {
		if e.IsDir() {
			built = append(built, e.Name())
		}
	}
	for _, b := range Builds {
		known = append(known, b.Dir)
	}
	sort.Strings(known)
	if strings.Join(built, ",") != strings.Join(known, ",") {
		return nil, invalidErr("pack: %s has builds %v; the release packages exactly %v", dist, built, known)
	}
	if len(sums) != len(Builds) {
		return nil, invalidErr("pack: %s/SHA256SUMS lists %d files, want %d", dist, len(sums), len(Builds))
	}

	// Read and check every binary first, so a refusal leaves nothing half-written.
	bins := map[string][]byte{}
	for _, b := range Builds {
		src := filepath.Join(dist, b.Dir, Binary)
		data, err := os.ReadFile(src)
		if err != nil {
			return nil, ioErr("pack: %v", err)
		}
		// An artifact changed after the build step's checksum is refused, not signed.
		if sums[b.Dir+"/"+Binary] != sha256Hex(data) {
			return nil, invalidErr("pack: %s does not match SHA256SUMS", src)
		}
		if err := CheckBinary(src, b); err != nil {
			return nil, err
		}
		bins[b.Dir] = data
	}

	files := map[string]string{}
	optional := map[string]string{}
	for _, p := range Platforms() {
		name := Package + "-" + p.ID
		data := bins[p.Build.Dir]
		key := name + "/bin/" + Binary
		if err := write(filepath.Join(out, key), data, 0o755); err != nil {
			return nil, err
		}
		files[key] = sha256Hex(data)
		manifest := map[string]any{
			"name":        name,
			"version":     version,
			"description": "Dispatch server binary for " + p.ID,
			"license":     "MIT",
			"os":          []string{"linux"},
			"cpu":         []string{p.Build.CPU},
			"libc":        []string{p.Libc},
			"files":       []string{"bin/"},
		}
		if err := write(filepath.Join(out, name, "package.json"), encode(manifest), 0o644); err != nil {
			return nil, err
		}
		optional[name] = version
	}
	// No scripts and no bin anywhere: nothing runs at install time, and the
	// binary reaches a host only through `vbcdx install service dispatch`, which
	// verifies it first.
	meta := map[string]any{
		"name":                 Package,
		"version":              version,
		"description":          "Dispatch server: verified and installed by `vbcdx install service dispatch`, never run from node_modules",
		"license":              "MIT",
		"files":                []string{"checksums.json", "checksums.json.minisig"},
		"optionalDependencies": optional,
	}
	if err := write(filepath.Join(out, Package, "package.json"), encode(meta), 0o644); err != nil {
		return nil, err
	}
	checksums := encode(map[string]any{"schema": 1, "package": Package, "version": version, "files": files})
	copies := []string{filepath.Join(out, "checksums.json"), filepath.Join(out, Package, "checksums.json")}
	for _, c := range copies {
		if err := write(c, checksums, 0o644); err != nil {
			return nil, err
		}
	}
	return copies, nil
}

// TrustedComment is the comment the installer requires, read from the
// checksums file itself, so a signature only ever names what it covers.
func TrustedComment(checksums []byte) (string, error) {
	var doc struct {
		Schema  json.RawMessage `json:"schema"`
		Package any             `json:"package"`
		Version any             `json:"version"`
	}
	if err := json.Unmarshal(checksums, &doc); err != nil {
		return "", invalidErr("sign: checksums.json is not JSON: %v", err)
	}
	version, _ := doc.Version.(string)
	if string(doc.Schema) != "1" || doc.Package != Package || !IsSemver(version) {
		return "", invalidErr("sign: checksums.json is not schema 1 for %s with a semantic version", Package)
	}
	return "vbcdx-release " + Package + " " + version, nil
}

// checkedRelease is what every signature covers, checked before one is made:
// the copies are byte-identical, the file is the installer's contract, and
// every binary it lists is still the one it names (re-hashed from beside the
// first copy, the root).
func checkedRelease(files []string) ([]byte, string, error) {
	if len(files) == 0 {
		return nil, "", usageErr("sign: no checksums.json given")
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		return nil, "", ioErr("sign: %v", err)
	}
	for _, f := range files[1:] {
		other, err := os.ReadFile(f)
		if err != nil {
			return nil, "", ioErr("sign: %v", err)
		}
		if !bytes.Equal(other, data) {
			return nil, "", invalidErr("sign: %s differs from %s", f, files[0])
		}
	}
	comment, err := TrustedComment(data)
	if err != nil {
		return nil, "", err
	}
	var doc struct {
		Files map[string]any `json:"files"`
	}
	_ = json.Unmarshal(data, &doc) // already parsed by TrustedComment
	if len(doc.Files) == 0 {
		return nil, "", invalidErr("sign: checksums.json lists no files")
	}
	root := filepath.Dir(files[0])
	for key, want := range doc.Files {
		if !strings.HasPrefix(key, Package+"-") || strings.Contains(key, "..") {
			return nil, "", invalidErr("sign: checksums.json lists %q, outside %s-<platform>/", key, Package)
		}
		path := filepath.Join(root, filepath.FromSlash(key))
		bin, err := os.ReadFile(path)
		if err != nil {
			return nil, "", ioErr("sign: %v", err)
		}
		if w, _ := want.(string); w != sha256Hex(bin) {
			return nil, "", invalidErr("sign: %s does not match checksums.json", path)
		}
	}
	return data, comment, nil
}

// The untrusted comments say which key made a signature.
const (
	ReleaseUntrustedComment  = "signature from the vbcdx release key"
	ContractUntrustedComment = "throwaway contract-test key: not a release signature"
)

func writeSignatures(files []string, sig string) error {
	for _, f := range files {
		if err := os.WriteFile(f+".minisig", []byte(sig), 0o644); err != nil {
			return ioErr("sign: %v", err)
		}
	}
	return nil
}

// SignRelease signs files (identical copies of one checksums.json, the root's
// first) with key, writing <file>.minisig beside each. pinned is the release
// key the installer trusts: a key that isn't it signs nothing.
func SignRelease(files []string, key SecretKey, pinned PublicKey) (string, error) {
	data, comment, err := checkedRelease(files)
	if err != nil {
		return "", err
	}
	pub := key.Public()
	if pub.ID != pinned.ID || !pub.Key.Equal(pinned.Key) {
		return "", invalidErr("sign: the release secret key does not match the pinned public key")
	}
	sig, err := Sign(key, data, ReleaseUntrustedComment, comment)
	if err != nil {
		return "", invalidErr("sign: %v", err)
	}
	return comment, writeSignatures(files, sig)
}

// ContractSign signs files with a throwaway key made here and never stored,
// for the CI contract test, and returns its public key line.
func ContractSign(files []string) (string, error) {
	data, comment, err := checkedRelease(files)
	if err != nil {
		return "", err
	}
	key, err := GenerateKey()
	if err != nil {
		return "", invalidErr("contract-sign: %v", err)
	}
	defer key.Wipe()
	sig, err := Sign(key, data, ContractUntrustedComment, comment)
	if err != nil {
		return "", invalidErr("contract-sign: %v", err)
	}
	if err := writeSignatures(files, sig); err != nil {
		return "", err
	}
	return key.Public().String(), nil
}

// KeyInputMax bounds the key input: a password line and a minisign key file
// (a few hundred bytes), with room to spare.
const KeyInputMax = 16 * 1024

// ParseKeyInput reads sign's stdin: the key's password on the first line
// (empty: the DEV release key is unencrypted), then the secret key file, as
// vbcdx-core's `xtask sign` takes it.
func ParseKeyInput(input []byte) (SecretKey, error) {
	if len(input) > KeyInputMax {
		return SecretKey{}, usageErr("sign: the key input is over %d bytes; it is a password line and a minisign key file", KeyInputMax)
	}
	first, rest, _ := bytes.Cut(input, []byte("\n"))
	if len(bytes.TrimSpace(rest)) == 0 {
		return SecretKey{}, usageErr("sign: stdin must be the key's password on the first line (empty if none), then the secret key file")
	}
	if len(bytes.TrimSuffix(first, []byte("\r"))) != 0 {
		return SecretKey{}, usageErr("sign: a password was given; the CI signer takes an unencrypted key only (an empty first line)")
	}
	key, err := ParseSecretKey(rest)
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			return SecretKey{}, err
		}
		return SecretKey{}, invalidErr("sign: %v", err)
	}
	return key, nil
}
