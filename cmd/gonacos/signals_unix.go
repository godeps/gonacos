//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/godeps/gonacos/pkg/server"
)

const childShutdownGrace = 10 * time.Second

// A cancellation cause retains the signal after the context has been canceled.
// The application therefore receives SIGTERM when a service manager sends it,
// and SIGINT when the user interrupts the CLI.
type terminationSignalError struct{ signal syscall.Signal }

func (e *terminationSignalError) Error() string { return e.signal.String() }

func terminationContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(context.Background())
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case sig := <-ch:
			cancel(&terminationSignalError{signal: sig.(syscall.Signal)})
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		signal.Stop(ch)
		cancel(context.Canceled)
	}
}

func childTerminationSignal(ctx context.Context) syscall.Signal {
	var cause *terminationSignalError
	if errors.As(context.Cause(ctx), &cause) {
		return cause.signal
	}
	return syscall.SIGINT
}

func runChildProcess(ctx context.Context, cmd *exec.Cmd) (int, error) {
	return runChildProcessWithGrace(ctx, cmd, childShutdownGrace)
}

// cmd must be constructed with exec.Command: cancellation is supervised here
// because exec.CommandContext and WaitDelay kill only the direct process.
func runChildProcessWithGrace(ctx context.Context, cmd *exec.Cmd, grace time.Duration) (int, error) {
	if ctx.Err() != nil {
		return 128 + int(childTerminationSignal(ctx)), nil
	}
	attrs := syscall.SysProcAttr{}
	if cmd.SysProcAttr != nil {
		attrs = *cmd.SysProcAttr
	}
	attrs.Setpgid, attrs.Pgid = true, 0
	cmd.SysProcAttr = &attrs
	// The group timer gets the first opportunity to close inherited descriptors.
	// WaitDelay is only a final bound on os/exec's I/O-copy goroutines.
	cmd.WaitDelay = grace + time.Second
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return 128 + int(childTerminationSignal(ctx)), nil
		}
		return 1, errors.New("could not start child process")
	}
	pgid := cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		// The command owns this group for its lifetime. Do not leave background
		// descendants running after the command itself has completed.
		if cleanupErr := signalChildGroup(pgid, syscall.SIGKILL); cleanupErr != nil {
			return 1, errors.New("could not clean up child process group")
		}
		return childExitStatus(err)
	case <-ctx.Done():
	}

	if err := signalChildGroup(pgid, childTerminationSignal(ctx)); err != nil {
		// A child may have exited while cancellation was being delivered. The
		// helper treats ESRCH as success, so a remaining error is a real failure.
		_ = signalChildGroup(pgid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		<-done
		return 1, errors.New("could not signal child process group")
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	var waitErr error
	finished := false
	for {
		if finished && !childGroupExists(pgid) {
			return childExitStatus(waitErr)
		}
		select {
		case waitErr = <-done:
			finished = true
			done = nil
		case <-tick.C:
		case <-timer.C:
			// The leader can exit before an uncooperative descendant. Always
			// terminate the whole group, including when Wait already completed.
			if err := signalChildGroup(pgid, syscall.SIGKILL); err != nil {
				_ = cmd.Process.Kill()
				if !finished {
					<-done
				}
				return 1, errors.New("could not terminate child process group")
			}
			if !finished {
				waitErr = <-done
			}
			return childExitStatus(waitErr)
		}
	}
}

func signalChildGroup(pgid int, sig syscall.Signal) error {
	err := syscall.Kill(-pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func childGroupExists(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return !errors.Is(err, syscall.ESRCH)
}

func childExitStatus(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), nil
		}
		if code := exitErr.ExitCode(); code >= 0 {
			return code, nil
		}
	}
	// Do not echo the command or arguments, which may contain application keys.
	return 1, errors.New("child process did not complete successfully")
}

func installSIGHUPReopen(ctx context.Context, srv *server.Server, stderr io.Writer) func() {
	ctx, cancel := context.WithCancel(ctx)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				if err := srv.ReopenAuditLog(); err != nil {
					fmt.Fprintf(stderr, "gonacos: audit log reopen failed: %v\n", err)
				}
			}
		}
	}()
	return cancel
}
