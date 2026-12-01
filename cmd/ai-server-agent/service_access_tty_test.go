package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const ttyFixtureSecret = " synthetic local input "

// Run the actual prompt in a separate process with a controlling PTY. A
// process signal must never be delivered to the Go test runner itself.
func TestServiceSecretTTYChild(t *testing.T) {
	mode := os.Getenv("ASA_SERVICE_SECRET_TTY_CHILD")
	if mode == "" {
		return
	}
	value, err := readServiceSecretFromTTY()
	if mode == "success" {
		if err != nil || value != ttyFixtureSecret {
			t.Fatal("hidden input did not preserve the exact synthetic value")
		}
	} else if err == nil || value != "" {
		t.Fatal("interrupted hidden input returned a credential")
	}
}

func TestServiceSecretTTYRestoration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		input  string
		signal syscall.Signal
	}{
		{name: "success", input: ttyFixtureSecret + "\n"},
		{name: "eof", input: "\x04"},
		{name: "ctrl-c", input: "\x03"},
		{name: "sigterm", signal: syscall.SIGTERM},
		{name: "sighup", signal: syscall.SIGHUP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			master := os.NewFile(uintptr(fd), "test-pty-master")
			defer master.Close()
			if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
				t.Fatal(err)
			}
			n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
			if err != nil {
				t.Fatal(err)
			}
			slaveFD, err := unix.Open(fmt.Sprintf("/dev/pts/%d", n), unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			slave := os.NewFile(uintptr(slaveFD), "test-pty-slave")
			defer slave.Close()
			before, err := unix.IoctlGetTermios(slaveFD, unix.TCGETS)
			if err != nil {
				t.Fatal(err)
			}
			before.Lflag |= unix.ECHO | unix.ICANON | unix.ISIG
			if err := unix.IoctlSetTermios(slaveFD, unix.TCSETS, before); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServiceSecretTTYChild$")
			cmd.Env = append(os.Environ(), "ASA_SERVICE_SECRET_TTY_CHILD="+tc.name)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := false
			defer func() {
				if !waited {
					cancel()
					_ = cmd.Wait()
				}
			}()
			if err := master.SetReadDeadline(time.Now().Add(8 * time.Second)); err != nil {
				t.Fatal(err)
			}
			want := "Enter target-service credential (hidden): "
			prompt := make([]byte, len(want))
			if _, err := io.ReadFull(master, prompt); err != nil || string(prompt) != want {
				t.Fatalf("hidden prompt unavailable: %q, %v", prompt, err)
			}
			during, err := unix.IoctlGetTermios(slaveFD, unix.TCGETS)
			if err != nil || during.Lflag&(unix.ECHO|unix.ECHONL) != 0 {
				t.Fatal("terminal echo was not disabled")
			}
			if tc.signal != 0 {
				if err := cmd.Process.Signal(tc.signal); err != nil {
					t.Fatal(err)
				}
			} else if _, err := master.Write([]byte(tc.input)); err != nil {
				t.Fatal(err)
			}
			err = cmd.Wait()
			waited = true
			after, readErr := unix.IoctlGetTermios(slaveFD, unix.TCGETS)
			if readErr != nil || *before != *after {
				t.Fatalf("original terminal settings were not restored: %v", readErr)
			}
			if err != nil {
				t.Fatalf("prompt subprocess failed: %v", err)
			}
			if err := master.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			output, _ := io.ReadAll(io.LimitReader(master, 4096))
			if bytes.Contains(output, []byte(ttyFixtureSecret)) {
				t.Fatal("hidden input was echoed")
			}
		})
	}
}
