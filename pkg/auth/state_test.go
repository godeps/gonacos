package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/godeps/gonacos/pkg/store"
)

// memoryAuthStateStore is a transactional test store with deterministic failure
// and replay injection. Real Redis and file adapters are covered separately.
type memoryAuthStateStore struct {
	mu             sync.Mutex
	state          store.State
	readErr        error
	writeErr       error
	replay         bool
	commitThenFail bool
	candidateBytes []json.RawMessage
}

func copyAuthRecord(s store.State) store.State {
	return store.State{Revision: s.Revision, Data: append(json.RawMessage(nil), s.Data...)}
}

func (m *memoryAuthStateStore) Load(ctx context.Context) (store.State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return store.State{}, err
	}
	if m.readErr != nil {
		return store.State{}, m.readErr
	}
	if m.state.Revision == 0 {
		return store.State{}, store.ErrStateNotFound
	}
	return copyAuthRecord(m.state), nil
}

func (m *memoryAuthStateStore) Initialize(ctx context.Context, seed json.RawMessage) (store.State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return store.State{}, err
	}
	if m.writeErr != nil {
		return store.State{}, m.writeErr
	}
	if m.state.Revision == 0 {
		m.state = store.State{Revision: 1, Data: append(json.RawMessage(nil), seed...)}
	}
	return copyAuthRecord(m.state), nil
}

func (m *memoryAuthStateStore) Update(ctx context.Context, apply func(store.State) (json.RawMessage, error)) (store.State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return store.State{}, err
	}
	if m.state.Revision == 0 {
		return store.State{}, store.ErrStateNotFound
	}
	data, err := apply(copyAuthRecord(m.state))
	if err != nil {
		return store.State{}, err
	}
	m.candidateBytes = append(m.candidateBytes, append(json.RawMessage(nil), data...))
	if m.replay {
		data, err = apply(copyAuthRecord(m.state))
		if err != nil {
			return store.State{}, err
		}
		m.candidateBytes = append(m.candidateBytes, append(json.RawMessage(nil), data...))
	}
	if m.writeErr != nil {
		return store.State{}, m.writeErr
	}
	if !bytes.Equal(m.state.Data, data) {
		m.state = store.State{Revision: m.state.Revision + 1, Data: append(json.RawMessage(nil), data...)}
	}
	if m.commitThenFail {
		return store.State{}, store.ErrStateCommitUncertain
	}
	return copyAuthRecord(m.state), nil
}

func newStateAuth(t *testing.T, backend store.StateStore, initialize bool) *Service {
	t.Helper()
	s := NewServiceWithSecret("shared-state-auth-test-signing-secret")
	if err := s.AttachStateStore(t.Context(), backend, initialize); err != nil {
		t.Fatal(err)
	}
	return s
}

func seedStateReader(t *testing.T, s *Service) LoginResult {
	t.Helper()
	if _, err := s.CreateUser("reader", "reader-password"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRole("reader-role", "reader"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreatePermission("reader-role", ConfigResource("prod", "APP", "app.env"), "r"); err != nil {
		t.Fatal(err)
	}
	login, err := s.Login("reader", "reader-password")
	if err != nil {
		t.Fatal(err)
	}
	return login
}

func TestStateStoreInitializationUsesCommittedIdentity(t *testing.T) {
	backend := &memoryAuthStateStore{}
	a := NewServiceWithSecret("shared-state-auth-test-signing-secret")
	if _, err := a.BootstrapAdmin("first-password"); err != nil {
		t.Fatal(err)
	}
	if err := a.AttachStateStore(t.Context(), backend, true); err != nil {
		t.Fatal(err)
	}
	b := NewServiceWithSecret("shared-state-auth-test-signing-secret")
	if _, err := b.BootstrapAdmin("stale-password"); err != nil {
		t.Fatal(err)
	}
	if err := b.AttachStateStore(t.Context(), backend, true); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Login(DefaultAdminUser, "stale-password"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("stale seed won initialization: %v", err)
	}
	login, err := b.Login(DefaultAdminUser, "first-password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.VerifyToken(login.AccessToken); err != nil {
		t.Fatalf("same committed credential must accept peer token: %v", err)
	}
	missing := NewService()
	if err := missing.AttachStateStore(t.Context(), &memoryAuthStateStore{}, false); !errors.Is(err, store.ErrStateNotFound) || !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("load-only attachment created missing state: %v", err)
	}
}

func TestStateStoreCrossInstanceRevocation(t *testing.T) {
	backend := &memoryAuthStateStore{}
	a, b := newStateAuth(t, backend, true), newStateAuth(t, backend, false)
	login := seedStateReader(t, a)
	resource := ConfigResource("prod", "APP", "app.env")
	claims, err := b.VerifyToken(login.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Authorize(claims, resource, "r"); err != nil {
		t.Fatal(err)
	}
	if err := a.DeletePermission("reader-role", resource, "r"); err != nil {
		t.Fatal(err)
	}
	if err := b.Authorize(claims, resource, "r"); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("peer still accepts removed permission: %v", err)
	}
	if err := a.CreatePermission("reader-role", resource, "r"); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteRole("reader-role", "reader"); err != nil {
		t.Fatal(err)
	}
	if err := b.Authorize(claims, resource, "r"); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("peer still accepts removed binding: %v", err)
	}
	if err := a.UpdateUser("reader", "new-password"); err != nil {
		t.Fatal(err)
	}
	if err := b.Authorize(claims, resource, "r"); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("claims survived password change between verify and authorize: %v", err)
	}
	if _, err := b.VerifyToken(login.AccessToken); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("peer accepts old token after password change: %v", err)
	}
	restarted := newStateAuth(t, backend, false)
	if _, err := restarted.VerifyToken(login.AccessToken); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("restart revived old token: %v", err)
	}
	current, err := restarted.Login("reader", "new-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteUser("reader"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.VerifyToken(current.AccessToken); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("peer accepts deleted user: %v", err)
	}
	if _, err := a.CreateUser("reader", "new-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.VerifyToken(current.AccessToken); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("same-name recreation revived token: %v", err)
	}
}

func TestStateStoreUnavailableRejectsCachedDecisions(t *testing.T) {
	backend := &memoryAuthStateStore{}
	a := newStateAuth(t, backend, true)
	if _, err := a.BootstrapAdmin("admin-password"); err != nil {
		t.Fatal(err)
	}
	login := seedStateReader(t, a)
	claims, err := a.VerifyToken(login.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	backend.readErr = errors.New("network unavailable")
	backend.writeErr = errors.New("write unavailable")
	backend.mu.Unlock()
	checks := []struct {
		name string
		run  func() error
	}{
		{"verify", func() error { _, err := a.VerifyToken(login.AccessToken); return err }},
		{"authorize", func() error { return a.Authorize(claims, ConfigResource("prod", "APP", "app.env"), "r") }},
		{"login", func() error { _, err := a.Login("reader", "reader-password"); return err }},
		{"list", func() error { _, err := a.ListUsers(1, 100, "", ""); return err }},
		{"snapshot", func() error { _, err := a.Snapshot(); return err }},
		{"has-admin", func() error { _, err := a.HasAdminChecked(t.Context()); return err }},
		{"roles", func() error { _, err := a.GetRolesChecked(t.Context(), "reader"); return err }},
		{"password-write", func() error { return a.UpdateUser("reader", "uncommitted-password") }},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			if err := check.run(); !errors.Is(err, store.ErrStateUnavailable) {
				t.Fatalf("cached state was used: %v", err)
			}
		})
	}
	if a.HasAdmin() || a.HasGlobalAdmin(DefaultAdminUser) || a.GetRoles("reader") != nil {
		t.Fatal("convenience accessors accepted cached state")
	}
	backend.mu.Lock()
	backend.readErr, backend.writeErr = nil, nil
	backend.mu.Unlock()
	b := newStateAuth(t, backend, false)
	if err := b.DeleteRole("reader-role", "reader"); err != nil {
		t.Fatal(err)
	}
	if err := a.Authorize(claims, ConfigResource("prod", "APP", "app.env"), "r"); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("recovery did not load latest state: %v", err)
	}
	if _, err := a.Login("reader", "reader-password"); err != nil {
		t.Fatalf("failed password update leaked into live state: %v", err)
	}
}

func TestStateStoreFailedAndUncertainCommit(t *testing.T) {
	backend := &memoryAuthStateStore{}
	a := newStateAuth(t, backend, true)
	login := seedStateReader(t, a)
	a.tokens.mu.Lock()
	generation := a.tokens.nextGen
	a.tokens.mu.Unlock()
	backend.mu.Lock()
	backend.writeErr = store.ErrStateUnavailable
	backend.mu.Unlock()
	if err := a.UpdateUser("reader", "failed-password"); !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatal(err)
	}
	a.tokens.mu.Lock()
	after := a.tokens.nextGen
	a.tokens.mu.Unlock()
	if after != generation {
		t.Fatal("failed commit revoked local tokens")
	}
	if _, err := a.VerifyToken(login.AccessToken); err != nil {
		t.Fatalf("failed commit changed credentials: %v", err)
	}
	backend.mu.Lock()
	backend.writeErr = nil
	backend.commitThenFail = true
	backend.mu.Unlock()
	if err := a.UpdateUser("reader", "committed-password"); !errors.Is(err, store.ErrStateCommitUncertain) {
		t.Fatalf("uncertain result lost: %v", err)
	}
	backend.mu.Lock()
	backend.commitThenFail = false
	backend.mu.Unlock()
	if _, err := a.VerifyToken(login.AccessToken); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("next check ignored commit that lost its response: %v", err)
	}
	if _, err := a.Login("reader", "committed-password"); err != nil {
		t.Fatal(err)
	}
}

func TestStateStoreCASReplayHasNoExternalEffects(t *testing.T) {
	backend := &memoryAuthStateStore{replay: true}
	a := newStateAuth(t, backend, true)
	if _, err := a.CreateUser("alice", "initial-password"); err != nil {
		t.Fatal(err)
	}
	if err := a.UpdateUser("alice", "updated-password"); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	candidates := append([]json.RawMessage(nil), backend.candidateBytes...)
	backend.mu.Unlock()
	if len(candidates) != 4 || !bytes.Equal(candidates[0], candidates[1]) || !bytes.Equal(candidates[2], candidates[3]) {
		t.Fatal("transaction replay regenerated credentials")
	}
	a.tokens.mu.Lock()
	generation := a.tokens.nextGen
	a.tokens.mu.Unlock()
	if generation != 1 {
		t.Fatalf("transaction replay revoked tokens %d times", generation)
	}
}

func TestStateStoreRevisionRegressionAndCorruptionReject(t *testing.T) {
	backend := &memoryAuthStateStore{}
	a := newStateAuth(t, backend, true)
	login := seedStateReader(t, a)
	older, err := backend.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.UpdateUser("reader", "new-password"); err != nil {
		t.Fatal(err)
	}
	latest, _ := backend.Load(t.Context())
	for _, tc := range []struct {
		name  string
		state store.State
	}{
		{"regression", older},
		{"same-revision-different-data", store.State{Revision: latest.Revision, Data: older.Data}},
		{"corrupt", store.State{Revision: latest.Revision + 1, Data: json.RawMessage(`{"users":[]}`)}},
		{"missing", store.State{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend.mu.Lock()
			backend.state = copyAuthRecord(tc.state)
			backend.mu.Unlock()
			if _, err := a.VerifyToken(login.AccessToken); !errors.Is(err, store.ErrStateUnavailable) {
				t.Fatalf("invalid stored state accepted: %v", err)
			}
			if err := a.DeleteUser("reader"); !errors.Is(err, store.ErrStateUnavailable) {
				t.Fatalf("invalid stored state overwritten: %v", err)
			}
			backend.mu.Lock()
			backend.state = copyAuthRecord(latest)
			backend.mu.Unlock()
		})
	}
	if _, err := a.Login("reader", "new-password"); err != nil {
		t.Fatalf("valid state did not recover: %v", err)
	}
}

type interceptAuthStore struct {
	store.StateStore
	beforeLoad   func()
	beforeUpdate func()
}

func (s *interceptAuthStore) Load(ctx context.Context) (store.State, error) {
	if s.beforeLoad != nil {
		s.beforeLoad()
	}
	return s.StateStore.Load(ctx)
}
func (s *interceptAuthStore) Update(ctx context.Context, apply func(store.State) (json.RawMessage, error)) (store.State, error) {
	if s.beforeUpdate != nil {
		s.beforeUpdate()
	}
	return s.StateStore.Update(ctx, apply)
}

func TestStateStoreLoginRechecksAfterPasswordVerification(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			backend := &memoryAuthStateStore{}
			a := newStateAuth(t, backend, true)
			if _, err := a.CreateUser("alice", "old-password"); err != nil {
				t.Fatal(err)
			}
			if legacy {
				if err := a.updateState(t.Context(), func(current *Service) error {
					current.users["alice"].Salt = "legacy-salt"
					current.users["alice"].Password = sha256Hex("legacy-salt" + "old-password")
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			intercept := &interceptAuthStore{StateStore: backend}
			b := newStateAuth(t, intercept, false)
			var changeErr error
			change := func() { changeErr = a.UpdateUser("alice", "new-password") }
			if legacy {
				var once sync.Once
				intercept.beforeUpdate = func() { once.Do(change) }
			} else {
				loads := 0
				intercept.beforeLoad = func() {
					loads++
					if loads == 2 {
						change()
					}
				}
			}
			if _, err := b.Login("alice", "old-password"); !errors.Is(err, ErrInvalidCredentials) {
				t.Fatalf("old password login survived concurrent update: %v", err)
			}
			if changeErr != nil {
				t.Fatal(changeErr)
			}
			if _, err := a.Login("alice", "new-password"); err != nil {
				t.Fatalf("migration overwrote the new credential: %v", err)
			}
		})
	}
}

func TestStateStoreRestoreAndValidation(t *testing.T) {
	backend := &memoryAuthStateStore{}
	a, b := newStateAuth(t, backend, true), newStateAuth(t, backend, false)
	oldToken := seedStateReader(t, a)
	record, _ := backend.Load(t.Context())
	var backup any
	if err := json.Unmarshal(record.Data, &backup); err != nil {
		t.Fatal(err)
	}
	if err := a.UpdateUser("reader", "replacement-password"); err != nil {
		t.Fatal(err)
	}
	before, _ := backend.Load(t.Context())
	if err := a.ValidateSnapshot(backup); err != nil {
		t.Fatal(err)
	}
	afterValidation, _ := backend.Load(t.Context())
	if afterValidation.Revision != before.Revision {
		t.Fatal("validation wrote persistent state")
	}
	if err := a.Restore(map[string]any{"users": []any{}}); err == nil {
		t.Fatal("incomplete restore accepted")
	}
	if _, err := b.VerifyToken(oldToken.AccessToken); !errors.Is(err, ErrExpiredToken) {
		t.Fatal("invalid restore changed credentials")
	}
	if err := a.Restore(backup); err != nil {
		t.Fatal(err)
	}
	after, _ := backend.Load(t.Context())
	if after.Revision <= before.Revision {
		t.Fatal("explicit restore did not commit a new revision")
	}
	// Explicit identity recovery deliberately restores the earlier password,
	// grants, and its still-unexpired tokens. It is not an automatic load.
	if _, err := b.VerifyToken(oldToken.AccessToken); err != nil {
		t.Fatalf("peer did not read explicit restored identity: %v", err)
	}
}

func TestStateStorePreservesUnboundRole(t *testing.T) {
	backend := &memoryAuthStateStore{}
	a := newStateAuth(t, backend, true)
	if _, err := a.CreateUser("alice", "alice-password"); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateRole("retained-role", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteUser("alice"); err != nil {
		t.Fatal(err)
	}
	b := newStateAuth(t, backend, false)
	if err := b.CreatePermission("retained-role", "resource", "r"); err != nil {
		t.Fatalf("unbound role disappeared in persisted state: %v", err)
	}
}

func TestStateStoreCanceledOperationsDoNotUseOrModifyState(t *testing.T) {
	backend := &memoryAuthStateStore{}
	s := newStateAuth(t, backend, true)
	login := seedStateReader(t, s)
	claims, err := s.VerifyToken(login.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	before, _ := backend.Load(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	checks := []func() error{
		func() error { _, err := s.LoginContext(ctx, "reader", "reader-password"); return err },
		func() error { _, err := s.VerifyTokenContext(ctx, login.AccessToken); return err },
		func() error { return s.AuthorizeContext(ctx, claims, ConfigResource("prod", "APP", "app.env"), "r") },
		func() error { _, err := s.CreateUserContext(ctx, "uncommitted", "uncommitted-password"); return err },
		func() error { return s.UpdateUserContext(ctx, "reader", "uncommitted-password") },
		func() error { return s.CreateRoleContext(ctx, "uncommitted-role", "reader") },
		func() error { return s.DeleteUserContext(ctx, "reader") },
		func() error { _, err := s.ListUsersContext(ctx, 1, 100, "", ""); return err },
		func() error { _, err := s.SnapshotContext(ctx); return err },
		func() error { return s.RestoreContext(ctx, snapshot) },
	}
	for i, check := range checks {
		if err := check(); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled operation %d: %v", i, err)
		}
	}
	after, _ := backend.Load(t.Context())
	if after.Revision != before.Revision || !bytes.Equal(after.Data, before.Data) {
		t.Fatal("canceled operation committed state")
	}
}

func TestStateStoreFailedOperationStillDetectsObservedRollback(t *testing.T) {
	backend := &memoryAuthStateStore{}
	a, b := newStateAuth(t, backend, true), newStateAuth(t, backend, false)
	older, _ := backend.Load(t.Context())
	if _, err := a.CreateUser("alice", "alice-password"); err != nil {
		t.Fatal(err)
	}
	// B observes A's newer state even though its own operation is rejected.
	if _, err := b.CreateUser("alice", "another-password"); !errors.Is(err, ErrUserExists) {
		t.Fatal(err)
	}
	backend.mu.Lock()
	backend.state = older
	backend.mu.Unlock()
	if err := b.RefreshState(t.Context()); !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("rollback after a rejected transaction was accepted: %v", err)
	}
}

func TestValidateSnapshotRejectsInvalidIdentityBeforeRestore(t *testing.T) {
	s := NewService()
	if _, err := s.CreateUser("alice", "alice-password"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRole("role", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreatePermission("role", "resource", "r"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ValidateSnapshot(snapshot); err != nil {
		t.Fatalf("own typed snapshot rejected: %v", err)
	}
	raw, _ := json.Marshal(snapshot)
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
	}{
		{"duplicate user", func(m map[string]any) { users := m["users"].([]any); m["users"] = append(users, users[0]) }},
		{"invalid credential", func(m map[string]any) { m["users"].([]any)[0].(map[string]any)["password"] = "invalid" }},
		{"missing enabled flag", func(m map[string]any) { delete(m["users"].([]any)[0].(map[string]any), "enabled") }},
		{"empty role", func(m map[string]any) { m["users"].([]any)[0].(map[string]any)["roles"] = []any{""} }},
		{"empty action", func(m map[string]any) { m["permissions"].([]any)[0].(map[string]any)["action"] = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bad map[string]any
			if err := json.Unmarshal(raw, &bad); err != nil {
				t.Fatal(err)
			}
			tc.edit(bad)
			if err := s.ValidateSnapshot(bad); err == nil {
				t.Fatal("malformed identity accepted")
			}
			if err := s.Restore(bad); err == nil {
				t.Fatal("malformed identity restored")
			}
			if _, err := s.Login("alice", "alice-password"); err != nil {
				t.Fatalf("invalid restore changed existing identity: %v", err)
			}
		})
	}
}
