package auth

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godeps/gonacos/pkg/store"
)

type heldAuthReadStore struct {
	store.StateStore
	blocked atomic.Bool
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (s *heldAuthReadStore) Load(ctx context.Context) (store.State, error) {
	if s.blocked.Load() {
		if s.calls.Add(1) == 1 {
			close(s.entered)
		}
		select {
		case <-s.release:
		case <-ctx.Done():
			return store.State{}, ctx.Err()
		}
	}
	return s.StateStore.Load(ctx)
}

type authWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (ctx *authWaitContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func TestStateContextCancellationWhileQueued(t *testing.T) {
	backend := &heldAuthReadStore{
		StateStore: &memoryAuthStateStore{},
		entered:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	s := newStateAuth(t, backend, true)
	login := seedStateReader(t, s)
	claims, err := s.VerifyToken(login.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	before, err := backend.StateStore.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(backend.release) }) }
	t.Cleanup(release)
	backend.blocked.Store(true)
	first := make(chan error, 1)
	go func() { first <- s.RefreshState(context.Background()) }()
	select {
	case <-backend.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not enter the backend")
	}

	tests := []struct {
		name string
		run  func(context.Context) error
	}{
		{"verify", func(ctx context.Context) error { _, err := s.VerifyTokenContext(ctx, login.AccessToken); return err }},
		{"authorize", func(ctx context.Context) error {
			return s.AuthorizeContext(ctx, claims, ConfigResource("prod", "APP", "app.env"), "r")
		}},
		{"login", func(ctx context.Context) error {
			_, err := s.LoginContext(ctx, "reader", "reader-password")
			return err
		}},
		{"has_admin", func(ctx context.Context) error { _, err := s.HasAdminChecked(ctx); return err }},
		{"role_write", func(ctx context.Context) error { return s.CreateRoleContext(ctx, "canceled-role", "reader") }},
		{"snapshot", func(ctx context.Context) error { _, err := s.SnapshotContext(ctx); return err }},
	}
	for _, tt := range tests {
		if !t.Run(tt.name, func(t *testing.T) {
			base, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx := &authWaitContext{Context: base, waiting: make(chan struct{})}
			done := make(chan error, 1)
			go func() { done <- tt.run(ctx) }()
			select {
			case <-ctx.waiting:
			case <-time.After(5 * time.Second):
				t.Fatal("request did not reach its cancellable wait")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) || !errors.Is(err, store.ErrStateUnavailable) {
					t.Fatalf("canceled request returned %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("canceled request waited for another request's backend I/O")
			}
		}) {
			return
		}
	}
	if backend.calls.Load() != 1 {
		t.Fatal("canceled queued requests entered the backend")
	}
	release()
	select {
	case err := <-first:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not finish")
	}
	backend.blocked.Store(false)
	after, err := backend.StateStore.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if before.Revision != after.Revision || !bytes.Equal(before.Data, after.Data) {
		t.Fatal("canceled requests changed auth state")
	}
	if _, err := s.VerifyToken(login.AccessToken); err != nil {
		t.Fatalf("service did not recover after the blocked read: %v", err)
	}
	if err := s.Authorize(claims, ConfigResource("prod", "APP", "app.env"), "r"); err != nil {
		t.Fatal(err)
	}
}
