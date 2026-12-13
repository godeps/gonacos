package auth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/godeps/gonacos/pkg/store"
)

// stateBinding is guarded by Service.stateMu. Revisions are only installed in
// increasing order; a backend rollback cannot cause stale authorization.
type stateBinding struct {
	backend  store.StateStore
	revision uint64
	digest   [sha256.Size]byte
}

// stateMutex orders backend access while letting canceled requests leave the
// queue without waiting for another request's storage operation.
type stateMutex struct {
	once sync.Once
	held chan struct{}
}

func (m *stateMutex) Lock(ctx context.Context) error {
	m.once.Do(func() { m.held = make(chan struct{}, 1) })
	select {
	case m.held <- struct{}{}:
		if err := ctx.Err(); err != nil {
			m.Unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *stateMutex) Unlock() { <-m.held }

type stateReadError struct{ cause error }

func (e *stateReadError) Error() string { return "auth state storage unavailable" }
func (e *stateReadError) Unwrap() []error {
	return []error{store.ErrStateUnavailable, e.cause}
}

func unavailableState(cause error) error {
	return &stateReadError{cause: cause}
}

// AttachStateStore binds the service to one persistent state. initialize=true
// imports the current in-memory state only when the backend is absent. Existing
// backend state always takes precedence. Bind before serving requests; a service
// cannot be rebound to a different store after successful attachment.
func (s *Service) AttachStateStore(ctx context.Context, backend store.StateStore, initialize bool) error {
	if err := checkAuthContext(ctx); err != nil {
		return err
	}
	if backend == nil {
		return fmt.Errorf("auth: nil state store")
	}
	if err := s.stateMu.Lock(ctx); err != nil {
		return unavailableState(err)
	}
	defer s.stateMu.Unlock()
	if err := ctx.Err(); err != nil {
		return unavailableState(err)
	}
	if s.state != nil {
		return fmt.Errorf("auth: state store already attached")
	}
	var record store.State
	var err error
	if initialize {
		s.mu.RLock()
		seed, encodeErr := json.Marshal(s.snapshotLocked())
		s.mu.RUnlock()
		if encodeErr != nil {
			return encodeErr
		}
		record, err = backend.Initialize(ctx, seed)
	} else {
		record, err = backend.Load(ctx)
	}
	if err != nil {
		return unavailableState(err)
	}
	current, err := decodeStoredAuth(record)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.installAuthLocked(current)
	s.mu.Unlock()
	s.state = &stateBinding{backend: backend, revision: record.Revision, digest: sha256.Sum256(record.Data)}
	return nil
}

// RefreshState loads current persistent state. An absent backend is the normal
// in-memory mode. Errors leave the local copy unchanged, but callers must reject
// the operation instead of using that copy as an authorization fallback.
func (s *Service) RefreshState(ctx context.Context) error {
	if err := checkAuthContext(ctx); err != nil {
		return err
	}
	if err := s.stateMu.Lock(ctx); err != nil {
		return unavailableState(err)
	}
	defer s.stateMu.Unlock()
	if err := ctx.Err(); err != nil {
		return unavailableState(err)
	}
	if s.state == nil {
		return nil
	}
	record, err := s.state.backend.Load(ctx)
	if err != nil {
		return unavailableState(err)
	}
	return s.installRecordLocked(record)
}

func (s *Service) validateRecordLocked(record store.State) error {
	if record.Revision == 0 {
		return unavailableState(fmt.Errorf("%w: missing auth revision", store.ErrStateCorrupt))
	}
	if s.state != nil {
		if record.Revision < s.state.revision {
			return unavailableState(fmt.Errorf("%w: auth state revision moved backwards", store.ErrStateCorrupt))
		}
		if record.Revision == s.state.revision && sha256.Sum256(record.Data) != s.state.digest {
			return unavailableState(fmt.Errorf("%w: auth data changed without a new revision", store.ErrStateCorrupt))
		}
	}
	return nil
}

func (s *Service) installRecordLocked(record store.State) error {
	if err := s.validateRecordLocked(record); err != nil {
		return err
	}
	current, err := decodeStoredAuth(record)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.installAuthLocked(current)
	s.mu.Unlock()
	s.state.revision = record.Revision
	s.state.digest = sha256.Sum256(record.Data)
	return nil
}

// updateState applies a pure state transformation. Persistent backends may
// replay it after a CAS conflict, so no token, audit or notification side effects
// belong inside apply. Only confirmed committed data replaces the local copy.
func (s *Service) updateState(ctx context.Context, apply func(*Service) error) error {
	if err := checkAuthContext(ctx); err != nil {
		return err
	}
	if err := s.stateMu.Lock(ctx); err != nil {
		return unavailableState(err)
	}
	defer s.stateMu.Unlock()
	if err := ctx.Err(); err != nil {
		return unavailableState(err)
	}
	if s.state == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return apply(s)
	}
	var operationErr error
	observedRevision, observedDigest := s.state.revision, s.state.digest
	record, err := s.state.backend.Update(ctx, func(current store.State) (json.RawMessage, error) {
		operationErr = nil
		if err := s.validateRecordLocked(current); err != nil {
			operationErr = err
			return nil, err
		}
		digest := sha256.Sum256(current.Data)
		if current.Revision < observedRevision || (current.Revision == observedRevision && digest != observedDigest) {
			operationErr = unavailableState(fmt.Errorf("%w: auth state changed backwards during update", store.ErrStateCorrupt))
			return nil, operationErr
		}
		candidate, err := decodeStoredAuth(current)
		if err != nil {
			operationErr = err
			return nil, err
		}
		observedRevision, observedDigest = current.Revision, digest
		if err := apply(candidate); err != nil {
			operationErr = err
			return nil, err
		}
		data, err := json.Marshal(candidate.snapshotLocked())
		operationErr = err
		return data, err
	})
	// Even a rejected operation observed authoritative state. A later load
	// must not accept a revision older than that observation.
	s.state.revision, s.state.digest = observedRevision, observedDigest
	if err != nil {
		if operationErr != nil && errors.Is(err, operationErr) {
			return err
		}
		return unavailableState(err)
	}
	return s.installRecordLocked(record)
}

func decodeStoredAuth(record store.State) (*Service, error) {
	if record.Revision == 0 {
		return nil, unavailableState(fmt.Errorf("%w: missing auth revision", store.ErrStateCorrupt))
	}
	var data any
	if err := json.Unmarshal(record.Data, &data); err != nil {
		return nil, unavailableState(fmt.Errorf("%w: invalid auth JSON", store.ErrStateCorrupt))
	}
	current, err := decodeAuthSnapshot(data)
	if err != nil {
		return nil, unavailableState(fmt.Errorf("%w: invalid auth snapshot", store.ErrStateCorrupt))
	}
	return current, nil
}

func (s *Service) installAuthLocked(current *Service) {
	s.users = current.users
	s.roles = current.roles
	s.userRoles = current.userRoles
	s.permissions = current.permissions
}

func checkAuthContext(ctx context.Context) error {
	if ctx == nil {
		return unavailableState(fmt.Errorf("context is required"))
	}
	if err := ctx.Err(); err != nil {
		return unavailableState(err)
	}
	return nil
}
