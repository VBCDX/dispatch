//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"testing"
	"unsafe"
)

// The interactive password path needs a real terminal: readPassword prompts
// twice without echo only when its input is one, and a pipe or a string reader
// takes the other branch. A pseudoterminal is that terminal, so every row
// below walks the same code a person at a keyboard does.

// r2b11Terminal is one pseudoterminal pair.
type r2b11Terminal struct {
	master, slave *os.File
}

// r2b11PTY opens a pseudoterminal.
func r2b11PTY(t *testing.T) *r2b11Terminal {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("opening a pseudoterminal: %v", err)
	}
	// Unlock the slave before opening it: /dev/pts/N answers EIO until then.
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		master.Close()
		t.Fatalf("unlocking the pseudoterminal's slave: %v", errno)
	}
	var n uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); errno != 0 {
		master.Close()
		t.Fatalf("asking the pseudoterminal for its number: %v", errno)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		t.Fatalf("opening the pseudoterminal's slave: %v", err)
	}
	t.Cleanup(func() {
		master.Close()
		slave.Close()
	})
	return &r2b11Terminal{master: master, slave: slave}
}

// r2b11Prompter is the writer the prompts go to. It records them on a pipe the
// row reads, and on its hangUpOn'th write it hangs up the terminal, which is
// what a session that drops between a prompt and the read that follows does.
// The hangup happens inside Write, so the read after the prompt is the read
// that fails: no timing is involved.
type r2b11Prompter struct {
	mu       sync.Mutex
	prompts  *os.File
	hangUp   func()
	hangUpOn int
	writes   int
	hungUp   bool
}

func (p *r2b11Prompter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n, err := p.prompts.Write(b)
	if err != nil {
		return n, err
	}
	p.writes++
	if !p.hungUp && p.writes == p.hangUpOn {
		p.hungUp = true
		if p.hangUp != nil {
			p.hangUp()
		}
	}
	return n, nil
}

// r2b11Prompts returns a fresh prompt pipe and the end the row reads.
func r2b11Prompts(t *testing.T) (write, read *os.File) {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatalf("making a pipe for the prompts: %v", err)
	}
	t.Cleanup(func() { read.Close() })
	return write, read
}

// r2b11Seen returns everything written to the prompt pipe once the row has
// closed its write end.
func r2b11Seen(t *testing.T, write, read *os.File) string {
	t.Helper()
	write.Close()
	b, err := io.ReadAll(read)
	if err != nil {
		t.Fatalf("reading the prompts: %v", err)
	}
	return string(b)
}

// TestR2B11UserCreateRefusesMismatchedPasswords walks the prompt a person
// sees: two reads, and the mismatch refused as a usage error.
func TestR2B11UserCreateRefusesMismatchedPasswords(t *testing.T) {
	term := r2b11PTY(t)
	write, read := r2b11Prompts(t)
	prompter := &r2b11Prompter{prompts: write}
	if _, err := term.master.Write([]byte("one password\nthe other one\n")); err != nil {
		t.Fatalf("typing the two passwords: %v", err)
	}
	err := userCmd(context.Background(),
		[]string{"create", "--email", "a@example.com"}, term.slave, prompter)
	var usage usageError
	// main.go:318-319: a mismatch is a usage error (exit 2), wrapped, so the
	// operator is told what to fix instead of getting a bare read error.
	if !errors.As(err, &usage) || !errors.Is(err, errPasswordsDiffer) {
		t.Fatalf("main.go:318-319: user create = %v; want a usage error for %v", err, errPasswordsDiffer)
	}
	if got, want := r2b11Seen(t, write, read), "Password: \nRepeat password: \n"; got != want {
		t.Errorf("the prompt = %q; want %q", got, want)
	}
}

// TestR2B11ReadPasswordPromptsOnATerminal covers the no-echo prompt itself:
// the two reads, the mismatch, and each read's failure. Every row also pins
// what the person sees, so a row cannot pass by taking the stdin branch,
// where no prompt is written.
func TestR2B11ReadPasswordPromptsOnATerminal(t *testing.T) {
	for _, row := range []struct {
		name string
		// typed is written to the keyboard before the call, as a person
		// types ahead of the prompt.
		typed string
		// hangUpOn is the prompt write after which the terminal hangs up:
		// 1 is before the first read, 3 before the second.
		hangUpOn int
		want     string
		wantErr  error
		// wantEIO means the row stops at a read on the hung-up terminal.
		wantEIO bool
		prompts string
	}{
		{
			// password.go:27-30,33-36,39,42
			name:    "matching passwords",
			typed:   "correct horse\ncorrect horse\n",
			want:    "correct horse",
			prompts: "Password: \nRepeat password: \n",
		},
		{
			// password.go:39-41
			name:    "passwords that differ",
			typed:   "correct horse\nbattery staple\n",
			wantErr: errPasswordsDiffer,
			prompts: "Password: \nRepeat password: \n",
		},
		{
			// password.go:31-32: the terminal is gone before the first read.
			name:     "the terminal hangs up before the first read",
			hangUpOn: 1,
			wantEIO:  true,
			prompts:  "Password: \n",
		},
		{
			// password.go:37-38: gone after the first answer, before the
			// confirmation read.
			name:     "the terminal hangs up before the second read",
			typed:    "correct horse\n",
			hangUpOn: 3,
			wantEIO:  true,
			prompts:  "Password: \nRepeat password: \n",
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			term := r2b11PTY(t)
			write, read := r2b11Prompts(t)
			prompter := &r2b11Prompter{prompts: write, hangUpOn: row.hangUpOn, hangUp: func() { term.master.Close() }}
			if row.typed != "" {
				if _, err := term.master.Write([]byte(row.typed)); err != nil {
					t.Fatalf("typing: %v", err)
				}
			}
			password, err := readPassword(term.slave, prompter, false)
			switch {
			case row.wantEIO && !errors.Is(err, syscall.EIO):
				t.Fatalf("readPassword = %q, %v; want the hung-up terminal's EIO", password, err)
			case !row.wantEIO && !errors.Is(err, row.wantErr):
				t.Fatalf("readPassword = %q, %v; want %q", password, err, row.wantErr)
			}
			if password != row.want {
				t.Errorf("readPassword = %q; want %q", password, row.want)
			}
			if got := r2b11Seen(t, write, read); got != row.prompts {
				t.Errorf("the prompt = %q; want %q", got, row.prompts)
			}
		})
	}
}
