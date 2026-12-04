package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Exit codes. main exits exitCode(err); the root help's list is rendered from
// exitCodeDocs below. exitcodes_test.go parses the exit consts out of this
// package and requires exitCodeDocs to name exactly those, so a code added
// here has to be documented before the test passes again.
//
// Convention: this block holds exit codes and nothing else, and every const in
// it is one. The test reads the block's names, so an unrelated const belongs in
// a block of its own rather than here.
const (
	exitSuccess = 0 // help, or a command that finished
	exitFailure = 1 // a command that ran and failed
	exitUsage   = 2 // the command line itself is wrong
)

// usageError marks a wrong command line, so main exits exitUsage. It keeps
// its cause for errors.Is.
type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

func usagef(format string, a ...any) error { return usageError{fmt.Errorf(format, a...)} }

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if errors.As(err, new(usageError)) {
		return exitUsage
	}
	return exitFailure
}

// command is one entry of the top-level help. The same entry is what
// `dispatch <command> --help` prints, so the two can't disagree.
type command struct {
	names    []string // what selects it: "serve"; "user create"; "version", "--version"
	synopsis string   // the command line as the help writes it
	desc     []string // its description, one help line each
	more     string   // extra text for the command's own help only
}

const descColumn = 41 // where descriptions start in the top-level help

var commands = []command{
	{names: []string{"serve"}, synopsis: "serve", desc: []string{"run the server (the default)"}},
	{names: []string{"user create"}, synopsis: "user create --email EMAIL [--name NAME] [--password-stdin]",
		desc: []string{"create a local account"}},
	{names: []string{"seed"}, synopsis: "seed", desc: []string{"load the demo data (skips rows that already exist)"}},
	{names: []string{"agent demo"}, synopsis: "agent demo [--url URL] [--say TEXT]",
		desc: []string{
			"run an example agent: prints what it receives and",
			"replies in the thread (tokens from DISPATCH_AGENT_TOKEN",
			"and DISPATCH_WORKSPACE_TOKEN)",
		},
		more: agentDetails},
	{names: []string{"link csr"}, synopsis: "link csr --key-out PATH --csr-out PATH",
		desc: []string{
			"make control-plane mode's Ed25519 key (0600) and a",
			"CSR for vbcdx-control services add dispatch --csr",
		}},
	{names: []string{"healthcheck"}, synopsis: "healthcheck", desc: []string{"exit 0 if /healthz answers (for containers)"}},
	{names: []string{"check"}, synopsis: "check [--env-file FILE]",
		desc: []string{
			"validate the settings (from FILE first, as systemd's",
			"EnvironmentFile= reads it) and, in control-plane mode, the",
			"service certificate and key; start nothing",
		}},
	{names: []string{"version", "--version"}, synopsis: "version, --version", desc: []string{`print "dispatch <version>"`}},
	{names: []string{"help", "-h", "-help", "--help"}, synopsis: "help, -h, --help", desc: []string{"print this message"}},
}

// exitCodeDoc documents one exit code in the root help: the first help line
// starts beside the code, the rest are continuation lines.
type exitCodeDoc struct {
	code int
	doc  []string
}

// exitCodeDocs is the help's "exit codes:" section, one entry per exit const.
// TestHelpListsExactlyTheExitCodesTheBinaryUses holds both ends: it reads the
// exit consts out of the package and requires this slice to name exactly
// those, and it runs the binary once per documented code, so an entry that no
// path returns fails too.
var exitCodeDocs = []exitCodeDoc{
	{exitSuccess, []string{"success, or help; for serve, a clean shutdown on SIGINT or SIGTERM"}},
	{exitFailure, []string{
		"a command that ran and failed, with the reason on stderr: invalid",
		"settings, a failed check or healthcheck, or the server stopping on an error",
	}},
	{exitUsage, []string{
		"a usage error: an unknown command or flag, a missing or extra argument, or",
		"a malformed value (an email that isn't one, a password too short)",
	}},
}

func renderExitCodes() string {
	var b strings.Builder
	b.WriteString("exit codes:\n")
	for _, d := range exitCodeDocs {
		fmt.Fprintf(&b, "  %d  %s\n", d.code, d.doc[0])
		for _, line := range d.doc[1:] {
			b.WriteString("     " + line + "\n")
		}
	}
	return b.String()
}

var exitCodesHelp = renderExitCodes()

var usage = renderUsage()

func renderUsage() string {
	var b strings.Builder
	b.WriteString("usage: dispatch [command]\n\ncommands:\n")
	for _, c := range commands {
		line := "  " + c.synopsis
		desc := c.desc
		if len(line) < descColumn {
			line += strings.Repeat(" ", descColumn-len(line)) + desc[0]
			desc = desc[1:]
		}
		b.WriteString(line + "\n")
		for _, d := range desc {
			b.WriteString(strings.Repeat(" ", descColumn) + d + "\n")
		}
	}
	b.WriteString("\n" + exitCodesHelp)
	return b.String()
}

// isHelpFlag is every spelling Go's flag package treats as a help request.
func isHelpFlag(a string) bool {
	switch a {
	case "-h", "--h", "-help", "--help":
		return true
	}
	return false
}

// wantsHelp reports whether a help flag appears after the command. Help
// wins over everything else on the line, so nothing runs.
func wantsHelp(args []string) bool {
	for _, a := range args {
		if isHelpFlag(a) {
			return true
		}
	}
	return false
}

// commandHelp is `dispatch <cmd> [<sub>] --help`: that command's entry, or
// for a group (user, agent, link) given without its sub-command, every
// entry in it. ok is false for a command the help doesn't list.
func commandHelp(cmd string, args []string) (string, bool) {
	var picked []command
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		picked = find(func(n string) bool { return n == cmd+" "+args[0] })
	}
	if picked == nil {
		picked = find(func(n string) bool { return n == cmd })
	}
	if picked == nil {
		picked = find(func(n string) bool { return strings.HasPrefix(n, cmd+" ") })
	}
	if picked == nil {
		return "", false
	}
	var b strings.Builder
	for i, c := range picked {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "usage: dispatch %s\n\n", c.synopsis)
		for _, d := range c.desc {
			b.WriteString(d + "\n")
		}
		if c.more != "" {
			b.WriteString("\n" + c.more)
		}
	}
	b.WriteString("\nexit codes: 0 ok, 1 failed, 2 usage error (dispatch --help has the details)\n")
	return b.String(), true
}

func find(match func(string) bool) []command {
	var out []command
	for _, c := range commands {
		for _, n := range c.names {
			if match(n) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// synopsisOf is the "usage: dispatch …" line for name, for usage errors.
func synopsisOf(name string) string {
	for _, c := range commands {
		if c.names[0] == name {
			return "usage: dispatch " + c.synopsis
		}
	}
	panic("no command " + name)
}

// A usage error never echoes what was typed, except a word shaped like a
// flag or command name: someone who pastes a password or token into the
// wrong place must not see it again on stderr (or in a log that keeps it).

var (
	nameShape = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	allHex    = regexp.MustCompile(`^[0-9a-f]+$`)
)

// shownName is s, with up to two leading dashes, if the rest looks like a
// flag or command name: lowercase letters, digits and dashes, starting with
// a letter, 1 to 32 long, and not all hex digits (a hex token can look like a
// word). Anything else is never shown.
func shownName(s string) (string, bool) {
	bare := strings.TrimPrefix(strings.TrimPrefix(s, "-"), "-")
	if !nameShape.MatchString(bare) || allHex.MatchString(bare) {
		return "", false
	}
	return s, true
}

// unknownCommand names the command only if it's name-shaped.
func unknownCommand(cmd, tail string) error {
	if shown, ok := shownName(cmd); ok {
		return usagef("unknown command %q %s", shown, tail)
	}
	return usagef("an unknown command %s", tail)
}

// flagProblem says what was wrong with the flags, from Go's error: the kind
// of problem and the flag's name, never the value or the raw argument.
func flagProblem(err error) string {
	msg := err.Error()
	for _, k := range []struct {
		re              *regexp.Regexp
		named, nameless string
	}{
		{regexp.MustCompile(`^flag provided but not defined: -(\S+)$`), "unknown flag --%s", "an unknown flag"},
		{regexp.MustCompile(`^flag needs an argument: -(\S+)$`), "--%s needs a value", "a flag needs a value"},
		{regexp.MustCompile(`^invalid (?:boolean )?value .* for (?:flag )?-([^\s:]+): `), "a bad value for --%s", "a bad flag value"},
	} {
		if m := k.re.FindStringSubmatch(msg); m != nil {
			if name, ok := shownName(m[1]); ok {
				return fmt.Sprintf(k.named, name)
			}
			return k.nameless
		}
	}
	return "bad flags"
}

// parseFlags parses args with fs, printing nothing (no Go "Usage of …"),
// and turns a bad flag into a usage error that names the flag (never its
// value) and ends with the command's synopsis.
func parseFlags(fs *flag.FlagSet, args []string, name string) error {
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return usagef("%s; %s", flagProblem(err), synopsisOf(name))
	}
	if fs.NArg() != 0 {
		return usagef("%d unexpected arguments after the flags; %s", fs.NArg(), synopsisOf(name))
	}
	return nil
}

// noArgs refuses anything after a command that takes no arguments, so a
// mistyped flag never starts the server or makes a request. It counts the
// arguments; it doesn't repeat them.
func noArgs(name string, args []string) error {
	if len(args) != 0 {
		return usagef("%s takes no arguments (got %d); %s", name, len(args), synopsisOf(name))
	}
	return nil
}
