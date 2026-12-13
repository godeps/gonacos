//go:build windows

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"time"

	"github.com/godeps/gonacos/pkg/server"
)

func terminationContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

// Windows does not support os.Process.Signal(os.Interrupt). Terminate the
// direct process safely; Unix process-group signaling is not used here.
func runChildProcess(ctx context.Context, cmd *exec.Cmd) (int, error) {
	if ctx.Err() != nil {
		return 130, nil
	}
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return 130, nil
		}
		return 1, errors.New("could not start child process")
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return childExitStatus(err)
	case <-ctx.Done():
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return 1, errors.New("could not terminate child process")
		}
		<-done
		return 130, nil
	}
}

func childExitStatus(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
		return exitErr.ExitCode(), nil
	}
	return 1, errors.New("child process did not complete successfully")
}

func installSIGHUPReopen(context.Context, *server.Server, io.Writer) func() {
	return func() {}
}
