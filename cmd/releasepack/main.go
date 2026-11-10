// Command releasepack packs and signs the Dispatch server's npm release, in
// the layout `vbcdx install service dispatch` verifies (internal/release):
//
//	releasepack pack VERSION DIST OUT
//	    DIST/<linux-amd64|linux-arm64>/dispatch + DIST/SHA256SUMS → OUT
//	releasepack sign --public-key FILE CHECKSUMS...
//	    stdin: an empty password line, then the unencrypted minisign secret key
//	releasepack contract-sign --public-key-out FILE CHECKSUMS...
//	    a throwaway key, for the CI contract test; its public key line to FILE
//
// Exit codes: 2 usage, 4 I/O, 5 the inputs disagree or a signature can't be made.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/VBCDX/dispatch/internal/release"
)

func main() {
	err := run(os.Args[1:], os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "releasepack:", err)
		code := 1
		var e *release.Error
		if errors.As(err, &e) {
			code = e.Code
		}
		os.Exit(code)
	}
}

func usage(f string, a ...any) error {
	return &release.Error{Code: release.ExitUsage, Msg: fmt.Sprintf(f, a...)}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return usage("usage: releasepack pack|sign|contract-sign …")
	}
	switch cmd, args := args[0], args[1:]; cmd {
	case "pack":
		if len(args) != 3 {
			return usage("usage: releasepack pack VERSION DIST OUT")
		}
		copies, err := release.Pack(args[0], args[1], args[2])
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "packed %s %s: %v\n", release.Package, args[0], copies)
		return nil
	case "sign":
		if len(args) < 3 || args[0] != "--public-key" {
			return usage("usage: releasepack sign --public-key FILE CHECKSUMS... (the key on stdin)")
		}
		pubText, err := os.ReadFile(args[1])
		if err != nil {
			return &release.Error{Code: release.ExitIO, Msg: fmt.Sprintf("sign: %v", err)}
		}
		pinned, err := release.ParsePublicKey(string(pubText))
		if err != nil {
			return &release.Error{Code: release.ExitInvalid, Msg: "sign: the pinned public key: " + err.Error()}
		}
		// One buffer, sized up front, wiped after: the key is never copied into a string.
		buf := make([]byte, release.KeyInputMax+1)
		n, err := io.ReadFull(stdin, buf)
		defer clear(buf)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return &release.Error{Code: release.ExitIO, Msg: "sign: reading the key from stdin failed"}
		}
		key, err := release.ParseKeyInput(buf[:n])
		if err != nil {
			return err
		}
		defer key.Wipe()
		comment, err := release.SignRelease(args[2:], key, pinned)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "signed %d copies: %s\n", len(args)-2, comment)
		return nil
	case "contract-sign":
		if len(args) < 3 || args[0] != "--public-key-out" {
			return usage("usage: releasepack contract-sign --public-key-out FILE CHECKSUMS...")
		}
		pub, err := release.ContractSign(args[2:])
		if err != nil {
			return err
		}
		if err := os.WriteFile(args[1], []byte(pub+"\n"), 0o644); err != nil {
			return &release.Error{Code: release.ExitIO, Msg: fmt.Sprintf("contract-sign: %v", err)}
		}
		return nil
	default:
		return usage("unknown command %q (want pack, sign or contract-sign)", cmd)
	}
}
