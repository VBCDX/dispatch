package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/VBCDX/dispatch/internal/vbcdx"
)

// linkCmd is `dispatch link csr`: control-plane mode's service key, made here so it
// never leaves this host, and the CSR the control plane signs.
func linkCmd(args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] != "csr" {
		return usageError{errors.New(synopsisOf("link csr"))}
	}
	fs := flag.NewFlagSet("link csr", flag.ContinueOnError)
	keyOut := fs.String("key-out", "", "")
	csrOut := fs.String("csr-out", "", "")
	if err := parseFlags(fs, args[1:], "link csr"); err != nil {
		return err
	}
	if *keyOut == "" || *csrOut == "" || *keyOut == *csrOut {
		return usagef("give --key-out and --csr-out, two different paths; %s", synopsisOf("link csr"))
	}
	// Refuse existing files before making anything.
	for _, f := range []struct{ flag, path string }{{"--key-out", *keyOut}, {"--csr-out", *csrOut}} {
		if _, err := os.Lstat(f.path); err == nil {
			return fmt.Errorf("the %s file exists; give a new path", f.flag)
		}
	}
	key, csr := vbcdx.NewKeyAndCSR()
	if err := writeNew(*keyOut, key, 0o600); err != nil {
		return err
	}
	if err := writeNew(*csrOut, csr, 0o644); err != nil {
		_ = os.Remove(*keyOut)
		return err
	}
	_, err := fmt.Fprintf(stdout, "key: %s (0600, never copy it)\ncsr: %s (give it to vbcdx-control services add dispatch --csr)\n", *keyOut, *csrOut)
	return err
}

// openFile is os.OpenFile, held in a variable so a test can hand writeNew a
// descriptor whose sync really fails: fsync on a pipe returns EINVAL, but
// writeNew opens the path itself, so the failing handle has to be injected.
var openFile = os.OpenFile

// writeNew creates path with mode (refusing an existing file) and syncs it.
func writeNew(path string, b []byte, mode os.FileMode) error {
	f, err := openFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
