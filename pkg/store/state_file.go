package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

type stateTempFile interface {
	io.Writer
	Name() string
	Chmod(os.FileMode) error
	Sync() error
	Close() error
}

type stateFileOps struct {
	createTemp func(string, string) (stateTempFile, error)
	replace    func(string, string) error
	syncDir    func(string) error
}

type fileStateStore struct {
	path  string
	codec *stateCodec
	ops   stateFileOps
}

// NewFileStateStore opens a logical state at path. A persistent sibling lock
// file coordinates all instances and processes using that path. Do not remove
// that lock file while any process uses the store. No state is created until
// Initialize succeeds.
func NewFileStateStore(path string, opts StateOptions) (StateStore, error) {
	codec, err := newStateCodec(opts)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, errors.New("state store: file path is required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, stateUnavailable("resolve state path", err)
	}
	dir := filepath.Dir(absolute)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, stateUnavailable("create state directory", err)
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, stateUnavailable("resolve state directory", err)
	}
	return &fileStateStore{
		path: filepath.Join(dir, filepath.Base(absolute)), codec: codec,
		ops: stateFileOps{
			createTemp: func(dir, pattern string) (stateTempFile, error) { return os.CreateTemp(dir, pattern) },
			replace:    replaceStateFile, syncDir: syncStateDirectory,
		},
	}, nil
}

func (s *fileStateStore) Load(ctx context.Context) (State, error) {
	return s.withLock(ctx, func() (State, bool, error) {
		state, err := s.loadLocked()
		return state, false, err
	})
}

func (s *fileStateStore) Initialize(ctx context.Context, seed json.RawMessage) (State, error) {
	return s.withLock(ctx, func() (State, bool, error) {
		state, err := s.loadLocked()
		if !errors.Is(err, ErrStateNotFound) {
			return state, false, err
		}
		state = State{Revision: 1, Data: append(json.RawMessage(nil), seed...)}
		committed, err := s.writeLocked(ctx, state)
		return state, committed, err
	})
}

func (s *fileStateStore) Update(ctx context.Context, fn func(State) (json.RawMessage, error)) (State, error) {
	if fn == nil {
		return State{}, errors.New("state store: update callback is required")
	}
	return s.withLock(ctx, func() (State, bool, error) {
		current, err := s.loadLocked()
		if err != nil {
			return State{}, false, err
		}
		next, err := fn(copyState(current))
		if err != nil {
			return State{}, false, err
		}
		if err := ctx.Err(); err != nil {
			return State{}, false, stateUnavailable("update canceled before commit", err)
		}
		if bytes.Equal(next, current.Data) {
			return current, false, nil
		}
		if current.Revision == ^uint64(0) {
			return State{}, false, stateUnavailable("revision exhausted", nil)
		}
		state := State{Revision: current.Revision + 1, Data: append(json.RawMessage(nil), next...)}
		committed, err := s.writeLocked(ctx, state)
		return state, committed, err
	})
}

func (s *fileStateStore) withLock(ctx context.Context, fn func() (State, bool, error)) (State, error) {
	if ctx == nil {
		return State{}, stateUnavailable("context is required", nil)
	}
	if err := ctx.Err(); err != nil {
		return State{}, stateUnavailable("operation canceled", err)
	}
	lock, err := openStateLock(s.path + ".lock")
	if err != nil {
		return State{}, stateUnavailable("open state lock", err)
	}
	if err := lockStateFile(ctx, lock); err != nil {
		_ = lock.Close()
		return State{}, stateUnavailable("acquire state lock", err)
	}
	released := false
	defer func() {
		if !released {
			_ = unlockStateFile(lock)
			_ = lock.Close()
		}
	}()
	if err := ctx.Err(); err != nil {
		return State{}, stateUnavailable("operation canceled", err)
	}
	state, committed, operationErr := fn()
	unlockErr := unlockStateFile(lock)
	closeErr := lock.Close()
	released = true
	if operationErr != nil {
		// In particular, preserve business callback errors exactly.
		return State{}, operationErr
	}
	if err := errors.Join(unlockErr, closeErr); err != nil {
		if committed {
			return State{}, stateUncertain("release state lock after commit", err)
		}
		return State{}, stateUnavailable("release state lock", err)
	}
	return copyState(state), nil
}

func (s *fileStateStore) loadLocked() (State, error) {
	info, err := os.Lstat(s.path)
	if os.IsNotExist(err) {
		return State{}, ErrStateNotFound
	}
	if err != nil {
		return State{}, stateUnavailable("stat state file", err)
	}
	// A directory, device, or symlink is not a state record.
	if !info.Mode().IsRegular() {
		return State{}, ErrStateCorrupt
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return State{}, stateUnavailable("read state file", err)
	}
	return s.codec.decode(raw)
}

func (s *fileStateStore) writeLocked(ctx context.Context, state State) (bool, error) {
	raw, err := s.codec.encode(state)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, stateUnavailable("write canceled before commit", err)
	}
	dir := filepath.Dir(s.path)
	file, err := s.ops.createTemp(dir, "."+filepath.Base(s.path)+".tmp-*")
	if err != nil {
		return false, stateUnavailable("create temporary state file", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
		_ = os.Remove(file.Name())
	}()
	if err := file.Chmod(0o600); err != nil {
		return false, stateUnavailable("set state file permissions", err)
	}
	if n, err := file.Write(raw); err != nil {
		return false, stateUnavailable("write temporary state file", err)
	} else if n != len(raw) {
		return false, stateUnavailable("write temporary state file", io.ErrShortWrite)
	}
	if err := file.Sync(); err != nil {
		return false, stateUnavailable("sync temporary state file", err)
	}
	closeErr := file.Close()
	closed = true
	if closeErr != nil {
		return false, stateUnavailable("close temporary state file", closeErr)
	}
	if err := ctx.Err(); err != nil {
		return false, stateUnavailable("write canceled before commit", err)
	}
	if err := s.ops.replace(file.Name(), s.path); err != nil {
		// Be conservative for filesystems that can lose a rename reply after
		// applying it. Reloading under the lock determines the visible state.
		return true, stateUncertain("replace state file", err)
	}
	if err := s.ops.syncDir(dir); err != nil {
		return true, stateUncertain("confirm state directory", err)
	}
	if err := ctx.Err(); err != nil {
		return true, stateUncertain("commit completed after cancellation", err)
	}
	return true, nil
}
