//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func unixHelperCommand(args ...string) *exec.Cmd {
	argv := append([]string{"-test.run=^TestUnixChildHelperProcess$", "--"}, args...)
	cmd := exec.Command(os.Args[0], argv...)
	cmd.Env = append(os.Environ(), "GONACOS_TEST_UNIX_CHILD=1", "GORACE=atexit_sleep_ms=0")
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	return cmd
}

func TestUnixChildPreservesExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name, mode, value string
		want              int
	}{
		{"explicit exit", "exit", "23", 23},
		{"interrupt", "self-signal", "2", 130},
		{"terminate", "self-signal", "15", 143},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, err := runChildProcess(context.Background(), unixHelperCommand(tc.mode, tc.value))
			if err != nil || code != tc.want {
				t.Fatalf("got exit code %d, error %v; want %d", code, err, tc.want)
			}
		})
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(&terminationSignalError{signal: syscall.SIGTERM})
	cmd := unixHelperCommand("exit", "0")
	code, err := runChildProcess(ctx, cmd)
	if err != nil || code != 143 || cmd.Process != nil {
		t.Fatal("an already canceled context must not start a child")
	}
}

func TestUnixTerminationContextPreservesSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			dir := t.TempDir()
			cmd := unixHelperCommand("context", dir)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait(); close(done) }()
			defer func() {
				_ = cmd.Process.Kill()
				<-done
			}()
			waitUnixTestFile(t, filepath.Join(dir, "ready"))
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			got := waitUnixTestFile(t, filepath.Join(dir, "cause"))
			if got != strconv.Itoa(int(sig)) {
				t.Fatalf("context lost the original signal: got %s", got)
			}
		})
	}
}

func TestUnixChildCancellationCleansProcessGroup(t *testing.T) {
	for _, tc := range []struct {
		name, leader, leaf string
		signal             syscall.Signal
		want               int
		forced             bool
	}{
		{"forward SIGINT", "wait", "exit", syscall.SIGINT, 17, false},
		{"forward SIGTERM", "wait", "exit", syscall.SIGTERM, 17, false},
		{"kill uncooperative group", "ignore", "ignore", syscall.SIGTERM, 137, true},
		{"clean descendants after leader exits", "exit", "ignore", syscall.SIGTERM, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := unixHelperCommand("tree", dir, tc.leader, tc.leaf)
			// Match the CLI's inherited files, without a test buffer retaining a
			// pipe after the leader exits. The leaf inherits these handles too.
			null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer null.Close()
			cmd.Stdin, cmd.Stdout, cmd.Stderr = null, null, null
			ctx, cancel := context.WithCancelCause(context.Background())
			type result struct {
				code int
				err  error
			}
			done := make(chan result, 1)
			const grace = 300 * time.Millisecond
			go func() {
				code, err := runChildProcessWithGrace(ctx, cmd, grace)
				done <- result{code, err}
				close(done)
			}()
			var pids struct{ Leader, Leaf int }
			defer func() {
				cancel(context.Canceled)
				if pids.Leader > 0 {
					_ = syscall.Kill(-pids.Leader, syscall.SIGKILL)
				}
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("child supervisor did not stop during cleanup")
				}
			}()
			if err := json.Unmarshal([]byte(waitUnixTestFile(t, filepath.Join(dir, "tree.ready"))), &pids); err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			cancel(&terminationSignalError{signal: tc.signal})
			select {
			case got := <-done:
				if got.err != nil || got.code != tc.want {
					t.Fatalf("exit code=%d error=%v; want %d", got.code, got.err, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("child supervisor did not complete")
			}
			if tc.forced && time.Since(started) < grace {
				t.Fatal("uncooperative descendants were not given the shutdown grace period")
			}
			for _, who := range []string{"leader", "leaf"} {
				got := waitUnixTestFile(t, filepath.Join(dir, who+".signal"))
				if got != strconv.Itoa(int(tc.signal)) {
					t.Fatalf("%s received signal %s instead of %d", who, got, tc.signal)
				}
			}
			waitUnixTestStopped(t, pids.Leader)
			waitUnixTestStopped(t, pids.Leaf)
		})
	}
}

func waitUnixTestFile(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil && len(data) != 0 {
			return string(data)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("helper did not create %s", filepath.Base(path))
	return ""
}

func waitUnixTestStopped(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		if runtime.GOOS == "linux" {
			// An orphan can remain as a zombie until the host's PID 1 reaps it.
			// It no longer runs or owns any file descriptors.
			data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if os.IsNotExist(err) {
				return
			}
			if end := strings.LastIndex(string(data), ") "); end >= 0 && len(data) > end+2 {
				if state := data[end+2]; state == 'Z' || state == 'X' {
					return
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("helper process %d is still running", pid)
}

func TestUnixChildHelperProcess(t *testing.T) {
	if os.Getenv("GONACOS_TEST_UNIX_CHILD") != "1" {
		return
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) < 3 {
		os.Exit(90)
	}
	args = args[1:]
	switch args[0] {
	case "exit":
		code, _ := strconv.Atoi(args[1])
		os.Exit(code)
	case "self-signal":
		value, _ := strconv.Atoi(args[1])
		sig := syscall.Signal(value)
		signal.Reset(sig)
		_ = syscall.Kill(os.Getpid(), sig)
		time.Sleep(time.Second)
		os.Exit(91)
	case "context":
		ctx, stop := terminationContext()
		defer stop()
		_ = os.WriteFile(filepath.Join(args[1], "ready"), []byte("ready"), 0o600)
		<-ctx.Done()
		_ = os.WriteFile(filepath.Join(args[1], "cause"), []byte(strconv.Itoa(int(childTerminationSignal(ctx)))), 0o600)
		os.Exit(0)
	case "tree", "leaf":
		dir := args[1]
		ch := make(chan os.Signal, 4)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		if args[0] == "leaf" {
			_ = os.WriteFile(filepath.Join(dir, "leaf.ready"), []byte("ready"), 0o600)
			for sig := range ch {
				_ = os.WriteFile(filepath.Join(dir, "leaf.signal"), []byte(strconv.Itoa(int(sig.(syscall.Signal)))), 0o600)
				if args[2] == "exit" {
					os.Exit(0)
				}
			}
		}
		leaf := unixHelperCommand("leaf", dir, args[3])
		leaf.Stdin, leaf.Stdout, leaf.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := leaf.Start(); err != nil {
			os.Exit(92)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(dir, "leaf.ready")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				os.Exit(93)
			}
			time.Sleep(5 * time.Millisecond)
		}
		data, _ := json.Marshal(struct{ Leader, Leaf int }{os.Getpid(), leaf.Process.Pid})
		_ = os.WriteFile(filepath.Join(dir, "tree.ready"), data, 0o600)
		for sig := range ch {
			_ = os.WriteFile(filepath.Join(dir, "leader.signal"), []byte(strconv.Itoa(int(sig.(syscall.Signal)))), 0o600)
			switch args[2] {
			case "wait":
				_ = leaf.Wait()
				os.Exit(17)
			case "exit":
				os.Exit(0)
			}
		}
	}
	os.Exit(94)
}
