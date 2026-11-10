package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/VBCDX/dispatch/internal/config"
	"github.com/VBCDX/dispatch/internal/vbcdx"
)

// checkCmd validates what serve would start with, and starts nothing: the
// settings, and in control-plane mode the service certificate and key (the leaf names
// vbcdx:service/dispatch, chains to the control CA and matches the key).
// `vbcdx install service dispatch-server` runs it before it starts the unit,
// and the unit runs it as ExecStartPre. It reads no database and opens no port.
//
// --env-file FILE first loads FILE as systemd's EnvironmentFile= would (the
// unit's settings), so the installer checks exactly what the unit will run
// with, as the unit's user, before it starts it.
func checkCmd(args []string, stdout io.Writer) error {
	switch {
	case len(args) == 0:
	case len(args) == 2 && args[0] == "--env-file":
		if err := loadEnvFile(args[1]); err != nil {
			return err
		}
	default:
		return usageError{errors.New(synopsisOf("check"))}
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	if cfg.Link == nil {
		_, err := fmt.Fprintf(stdout, "dispatch check: ok (standalone, listen %s)\n", cfg.ListenAddr)
		return err
	}
	if _, err := vbcdx.LoadIdentity(cfg.Link.CertFile, cfg.Link.KeyFile); err != nil {
		return fmt.Errorf("control-plane mode: %w", err)
	}
	_, err = fmt.Fprintf(stdout, "dispatch check: ok (control-plane mode, listen %s, link %s, control %s)\n",
		cfg.ListenAddr, cfg.Link.Addr, cfg.Link.ControlURL)
	return err
}

// loadEnvFile sets each KEY=VALUE line of path in the environment: the subset
// of systemd's EnvironmentFile= the installer writes (no quotes, no
// continuation lines). Blank lines and lines starting with # or ; are skipped.
// A line that isn't KEY=VALUE is refused, naming its line number only, never
// its text (a value may be a secret).
func loadEnvFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		// Name the flag, not the path: a path is whatever was typed.
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return fmt.Errorf("--env-file: can't read the file: %w", err)
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || !envKey(k) || strings.ContainsAny(v, "\"'") {
			return fmt.Errorf("--env-file: line %d is not KEY=VALUE (unquoted)", n)
		}
		if err := os.Setenv(k, v); err != nil {
			return fmt.Errorf("--env-file: line %d: %w", n, err)
		}
	}
	return sc.Err()
}

func envKey(k string) bool {
	if k == "" || (k[0] >= '0' && k[0] <= '9') {
		return false
	}
	for _, c := range k {
		if !(c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}
