package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"
)

func stateTestFileStore(t *testing.T, path string) *fileStateStore {
	t.Helper()
	store, err := NewFileStateStore(path, stateTestOptions())
	if err != nil {
		t.Fatal(err)
	}
	return store.(*fileStateStore)
}

func TestFileStatePermissionsAndIndependentReaders(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	path := filepath.Join(dir, "state.json")
	first := stateTestFileStore(t, path)
	second := stateTestFileStore(t, path)
	ctx := context.Background()
	if _, err := first.Initialize(ctx, json.RawMessage("0")); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Update(ctx, stateIncrement); err != nil {
		t.Fatal(err)
	}
	loaded, err := first.Load(ctx)
	if err != nil || loaded.Revision != 2 || string(loaded.Data) != "1" {
		t.Fatal("independent store returned cached state")
	}
	if runtime.GOOS != "windows" {
		for _, item := range []struct {
			path string
			mode os.FileMode
		}{{dir, 0o700}, {path, 0o600}, {path + ".lock", 0o600}} {
			info, err := os.Stat(item.path)
			if err != nil || info.Mode().Perm() != item.mode {
				t.Fatalf("unexpected permissions for %s: %v", filepath.Base(item.path), err)
			}
		}
	}
	if _, err := os.Stat(path + ".hmac"); !os.IsNotExist(err) {
		t.Fatal("state integrity depends on a separately committed HMAC file")
	}
	if err := os.WriteFile(path, []byte("damaged-state"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Initialize(ctx, json.RawMessage("123")); !errors.Is(err, ErrStateCorrupt) {
		t.Fatal("Initialize overwrote a corrupt existing file")
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "damaged-state" {
		t.Fatal("corrupt state was silently replaced")
	}
}

func TestFileStateConcurrentInstances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	ctx := context.Background()
	const workers, changes = 8, 10
	stores := make([]*fileStateStore, workers)
	for i := range stores {
		stores[i] = stateTestFileStore(t, path)
	}
	if _, err := stores[0].Initialize(ctx, json.RawMessage("0")); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	failures := make(chan error, workers)
	for _, store := range stores {
		group.Add(1)
		go func(store *fileStateStore) {
			defer group.Done()
			for range changes {
				if _, err := store.Update(ctx, stateIncrement); err != nil {
					failures <- err
					return
				}
			}
		}(store)
	}
	group.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	state, err := stores[0].Load(ctx)
	if err != nil || string(state.Data) != strconv.Itoa(workers*changes) || state.Revision != workers*changes+1 {
		t.Fatalf("concurrent file updates were lost: revision=%d error=%v", state.Revision, err)
	}
}

func TestFileStateLockWaitHonorsContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	first := stateTestFileStore(t, path)
	second := stateTestFileStore(t, path)
	if _, err := first.Initialize(context.Background(), json.RawMessage("0")); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		_, err := first.Update(context.Background(), func(current State) (json.RawMessage, error) {
			close(entered)
			<-release
			return stateIncrement(current)
		})
		finished <- err
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := second.Load(ctx)
	close(release)
	updateErr := <-finished
	if !errors.Is(err, ErrStateUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock wait ignored its context: %v", err)
	}
	if updateErr != nil {
		t.Fatal(updateErr)
	}
}

func TestFileStateCallbackPanicReleasesLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store := stateTestFileStore(t, path)
	if _, err := store.Initialize(context.Background(), json.RawMessage("0")); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("test callback did not panic")
			}
		}()
		_, _ = store.Update(context.Background(), func(State) (json.RawMessage, error) {
			panic("test callback panic")
		})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	state, err := stateTestFileStore(t, path).Load(ctx)
	if err != nil || state.Revision != 1 {
		t.Fatalf("panic retained the OS lock or changed state: %v", err)
	}
}

type stateFaultFile struct {
	*os.File
	stage string
}

func (f *stateFaultFile) Chmod(mode os.FileMode) error {
	if f.stage == "chmod" {
		return io.ErrUnexpectedEOF
	}
	return f.File.Chmod(mode)
}

func (f *stateFaultFile) Write(data []byte) (int, error) {
	if f.stage == "write" {
		n, _ := f.File.Write(data[:len(data)/2])
		return n, io.ErrUnexpectedEOF
	}
	if f.stage == "short-write" {
		return f.File.Write(data[:len(data)/2])
	}
	return f.File.Write(data)
}

func (f *stateFaultFile) Sync() error {
	if f.stage == "sync" {
		return io.ErrUnexpectedEOF
	}
	return f.File.Sync()
}

func (f *stateFaultFile) Close() error {
	err := f.File.Close()
	if f.stage == "close" && err == nil {
		return io.ErrUnexpectedEOF
	}
	return err
}

func TestFileStateFailuresBeforeReplacePreserveState(t *testing.T) {
	for _, stage := range []string{"create", "chmod", "write", "short-write", "sync", "close"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			store := stateTestFileStore(t, path)
			ctx := context.Background()
			if _, err := store.Initialize(ctx, json.RawMessage("0")); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			store.ops.createTemp = func(dir, pattern string) (stateTempFile, error) {
				if stage == "create" {
					return nil, io.ErrUnexpectedEOF
				}
				file, err := os.CreateTemp(dir, pattern)
				if err != nil {
					return nil, err
				}
				return &stateFaultFile{File: file, stage: stage}, nil
			}
			_, err = store.Update(ctx, stateIncrement)
			if !errors.Is(err, ErrStateUnavailable) || errors.Is(err, ErrStateCommitUncertain) {
				t.Fatalf("pre-commit failure reported incorrectly: %v", err)
			}
			after, readErr := os.ReadFile(path)
			if readErr != nil || !bytes.Equal(before, after) {
				t.Fatal("pre-commit failure replaced the original state")
			}
			matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".state.json.tmp-*"))
			if err != nil || len(matches) != 0 {
				t.Fatal("failed write left temporary state files")
			}
		})
	}
}

func TestFileStateUncertainCommitCanBeResolvedByLoad(t *testing.T) {
	for _, stage := range []string{"replace-rejected", "replace-reply-lost", "directory-sync", "canceled-after-replace"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			store := stateTestFileStore(t, path)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if _, err := store.Initialize(ctx, json.RawMessage("0")); err != nil {
				t.Fatal(err)
			}
			wantRevision, wantData := uint64(2), "1"
			switch stage {
			case "replace-rejected":
				wantRevision, wantData = 1, "0"
				store.ops.replace = func(string, string) error { return io.ErrUnexpectedEOF }
			case "replace-reply-lost":
				store.ops.replace = func(from, to string) error {
					if err := replaceStateFile(from, to); err != nil {
						return err
					}
					return io.ErrUnexpectedEOF
				}
			case "directory-sync":
				store.ops.syncDir = func(string) error { return io.ErrUnexpectedEOF }
			case "canceled-after-replace":
				store.ops.syncDir = func(dir string) error {
					if err := syncStateDirectory(dir); err != nil {
						return err
					}
					cancel()
					return nil
				}
			}
			calls := 0
			_, err := store.Update(ctx, func(current State) (json.RawMessage, error) {
				calls++
				return stateIncrement(current)
			})
			if !errors.Is(err, ErrStateCommitUncertain) || !errors.Is(err, ErrStateUnavailable) || calls != 1 {
				t.Fatalf("uncertain write was replayed or misclassified: %v", err)
			}
			if stage == "canceled-after-replace" && !errors.Is(err, context.Canceled) {
				t.Fatal("post-commit cancellation was not preserved")
			}
			state, err := stateTestFileStore(t, path).Load(context.Background())
			if err != nil || state.Revision != wantRevision || string(state.Data) != wantData {
				t.Fatalf("could not load the actual committed record: %v", err)
			}
		})
	}
}

func stateHelperCommand(ctx context.Context, mode, path, count string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFileStateProcessHelper$", "--", mode, path, count)
	cmd.Env = append(os.Environ(), "GONACOS_STATE_STORE_TEST_HELPER=1", "GORACE=atexit_sleep_ms=0")
	return cmd
}

func TestFileStateConcurrentProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store := stateTestFileStore(t, path)
	if _, err := store.Initialize(context.Background(), json.RawMessage("0")); err != nil {
		t.Fatal(err)
	}
	const workers, changes = 4, 8
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	commands := make([]*exec.Cmd, 0, workers)
	outputs := make([]*bytes.Buffer, 0, workers)
	for range workers {
		cmd := stateHelperCommand(ctx, "increment", path, strconv.Itoa(changes))
		output := &bytes.Buffer{}
		cmd.Stdout, cmd.Stderr = output, output
		if err := cmd.Start(); err != nil {
			cancel()
			for _, started := range commands {
				_ = started.Wait()
			}
			t.Fatal(err)
		}
		commands = append(commands, cmd)
		outputs = append(outputs, output)
	}
	for i, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Errorf("helper %d: %v: %s", i, err, outputs[i].String())
		}
	}
	state, err := store.Load(context.Background())
	if err != nil || state.Revision != workers*changes+1 || string(state.Data) != strconv.Itoa(workers*changes) {
		t.Fatalf("independent processes lost updates: revision=%d error=%v", state.Revision, err)
	}
}

func TestFileStateProcessCrashLeavesWholeRecord(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		exit     int
		revision uint64
		data     string
	}{
		{"crash-before-replace", 41, 1, "0"},
		{"crash-after-replace", 42, 2, "1"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			store := stateTestFileStore(t, path)
			if _, err := store.Initialize(context.Background(), json.RawMessage("0")); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			output, err := stateHelperCommand(ctx, tc.mode, path, "1").CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != tc.exit {
				t.Fatalf("unexpected helper exit: %v: %s", err, output)
			}
			state, err := stateTestFileStore(t, path).Load(context.Background())
			if err != nil || state.Revision != tc.revision || string(state.Data) != tc.data {
				t.Fatalf("process interruption produced a partial or unreadable record: %v", err)
			}
		})
	}
}

// TestFileStateProcessHelper is invoked only by the subprocess tests above.
// Exiting inside the private file operations simulates a process stopping
// between fsync/rename steps without executing Go cleanup. It does not model
// loss of filesystem or device write caches during a power failure.
func TestFileStateProcessHelper(t *testing.T) {
	if os.Getenv("GONACOS_STATE_STORE_TEST_HELPER") != "1" {
		return
	}
	index := 0
	for index < len(os.Args) && os.Args[index] != "--" {
		index++
	}
	if index+3 >= len(os.Args) {
		os.Exit(40)
	}
	mode, path := os.Args[index+1], os.Args[index+2]
	count, err := strconv.Atoi(os.Args[index+3])
	if err != nil {
		os.Exit(40)
	}
	backend, err := NewFileStateStore(path, stateTestOptions())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(43)
	}
	store := backend.(*fileStateStore)
	switch mode {
	case "increment":
	case "crash-before-replace":
		store.ops.replace = func(string, string) error { os.Exit(41); return nil }
	case "crash-after-replace":
		store.ops.syncDir = func(string) error { os.Exit(42); return nil }
	default:
		os.Exit(40)
	}
	for range count {
		if _, err := store.Update(context.Background(), stateIncrement); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(43)
		}
	}
	os.Exit(0)
}
