package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// State is one committed value. Revision starts at one and increases whenever
// Update changes Data. Callers own the returned Data slice.
type State struct {
	Revision uint64
	Data     json.RawMessage
}

// StateStore serializes changes to one named state. An Update callback may run
// more than once after a concurrent writer wins; it must not have side effects.
// Callback errors are returned unchanged. Missing state is never silently
// recreated by Update.
type StateStore interface {
	Load(context.Context) (State, error)
	Initialize(context.Context, json.RawMessage) (State, error)
	Update(context.Context, func(State) (json.RawMessage, error)) (State, error)
}

// StateOptions controls the self-contained record. Name is required and binds
// records to their logical store. EncryptionKey is empty or a 32-byte AES-GCM
// key. HMACKey optionally authenticates the complete stored record.
type StateOptions struct {
	Name          string
	EncryptionKey []byte
	HMACKey       []byte
}

var (
	ErrStateUnavailable = errors.New("state storage unavailable")
	ErrStateNotFound    = errors.New("state not found")
	ErrStateCorrupt     = errors.New("state is corrupt or cannot be authenticated")

	// The write may already have committed. Callers must reload state before
	// deciding whether to try the operation again.
	ErrStateCommitUncertain = fmt.Errorf("%w: commit outcome is uncertain", ErrStateUnavailable)
)

// stateStorageError keeps storage diagnostics available to errors.Is/As while
// its default message does not echo stored values, keys, or remote reply text.
type stateStorageError struct {
	kind  error
	op    string
	cause error
}

func (e *stateStorageError) Error() string { return e.kind.Error() + ": " + e.op }
func (e *stateStorageError) Unwrap() []error {
	if e.cause == nil {
		return []error{e.kind}
	}
	return []error{e.kind, e.cause}
}

func stateUnavailable(op string, cause error) error {
	return &stateStorageError{kind: ErrStateUnavailable, op: op, cause: cause}
}

func stateUncertain(op string, cause error) error {
	return &stateStorageError{kind: ErrStateCommitUncertain, op: op, cause: cause}
}

func copyState(s State) State {
	return State{Revision: s.Revision, Data: append(json.RawMessage(nil), s.Data...)}
}
