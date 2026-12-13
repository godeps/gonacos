package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godeps/gonacos/pkg/store"
)

// observedConfigStore reports entry into the real backend, so cancellation is
// exercised after an operation starts waiting rather than before its first call.
type observedConfigStore struct {
	store.StateStore
	entered chan string
}

func (s *observedConfigStore) Load(ctx context.Context) (store.State, error) {
	if s.entered != nil {
		s.entered <- "load"
	}
	return s.StateStore.Load(ctx)
}

func (s *observedConfigStore) Update(ctx context.Context, change func(store.State) (json.RawMessage, error)) (store.State, error) {
	if s.entered != nil {
		s.entered <- "update"
	}
	return s.StateStore.Update(ctx, change)
}

func TestStateContextCancellationWhileFileLocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.state")
	backend, err := store.NewFileStateStore(path, store.StateOptions{Name: "config"})
	if err != nil {
		t.Fatal(err)
	}
	observed := &observedConfigStore{StateStore: backend}
	s := attachedConfig(t, observed, true)
	publishConfig(t, s, "app", "before")
	item, err := s.Get("public", "G", "app")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	before, err := backend.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	beforeMemory := configMemoryJSON(t, s)
	var pushes, syncs atomic.Int32
	s.SetPushFunc(func(string, string, string) { pushes.Add(1) })
	s.SetSyncFunc(func(string, []byte) error { syncs.Add(1); return nil })

	// A separate store instance holds the actual OS file lock while every
	// public API below tries to read or modify the same state file.
	blocker, err := store.NewFileStateStore(path, store.StateOptions{Name: "config"})
	if err != nil {
		t.Fatal(err)
	}
	holding, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var releaseOnce sync.Once
	releaseLock := func() { releaseOnce.Do(func() { close(release) }) }
	go func() {
		_, err := blocker.Update(context.Background(), func(current store.State) (json.RawMessage, error) {
			close(holding)
			<-release
			return current.Data, nil
		})
		finished <- err
	}()
	t.Cleanup(releaseLock)
	select {
	case <-holding:
	case <-time.After(5 * time.Second):
		t.Fatal("file lock was not acquired")
	}

	observed.entered = make(chan string, 1)
	tests := []struct {
		name string
		run  func(context.Context) error
	}{
		{"get", func(ctx context.Context) error { _, err := s.GetContext(ctx, "public", "G", "app"); return err }},
		{"client", func(ctx context.Context) error {
			_, _, err := s.GetForClientContext(ctx, "127.0.0.1", "public", "G", "app")
			return err
		}},
		{"list", func(ctx context.Context) error {
			_, err := s.ListContext(ctx, "public", "G", "", "", 1, 10)
			return err
		}},
		{"history", func(ctx context.Context) error {
			_, err := s.HistoryListContext(ctx, "public", "G", "app", 1, 10)
			return err
		}},
		{"capacity", func(ctx context.Context) error { _, err := s.GetCapacityContext(ctx, "public", "G"); return err }},
		{"beta", func(ctx context.Context) error { _, err := s.GetBetaContext(ctx, "public", "G", "app"); return err }},
		{"snapshot", func(ctx context.Context) error { _, err := s.SnapshotContext(ctx); return err }},
		{"listen", func(ctx context.Context) error {
			_, err := s.BatchListenStrictContext(ctx, "127.0.0.1", []ConfigListenContext{{Tenant: "public", Group: "G", DataID: "app"}})
			return err
		}},
		{"list_gray", func(ctx context.Context) error {
			_, err := s.ListGrayStrictContext(ctx, "public", "G", "app", "")
			return err
		}},
		{"count", func(ctx context.Context) error { _, err := s.CountAllByNamespaceStrictContext(ctx); return err }},
		{"metrics", func(ctx context.Context) error {
			_, err := s.ClusterClientMetricsStrictContext(ctx, "127.0.0.1", "public", "G", "app")
			return err
		}},
		{"publish", func(ctx context.Context) error { return s.PublishContext(ctx, configRequest("app", "after")) }},
		{"publish_beta", func(ctx context.Context) error {
			req := configRequest("app", "after")
			req.BetaIPs = "127.0.0.1"
			return s.PublishContext(ctx, req)
		}},
		{"delete", func(ctx context.Context) error { return s.DeleteContext(ctx, "public", "G", "app") }},
		{"delete_beta", func(ctx context.Context) error { return s.DeleteBetaContext(ctx, "public", "G", "app") }},
		{"metadata", func(ctx context.Context) error {
			return s.UpdateMetadataContext(ctx, "public", "G", "app", "after", "tag")
		}},
		{"update_capacity", func(ctx context.Context) error { return s.UpdateCapacityContext(ctx, "public", "G", 5, 1024, 5, 1024) }},
		{"delete_ids", func(ctx context.Context) error { return s.DeleteByIDsContext(ctx, []string{item.ID}) }},
		{"clone", func(ctx context.Context) error {
			_, err := s.CloneContext(ctx, []CloneRequest{{SourceID: item.ID, TargetNamespace: "public", TargetGroupName: "G", TargetDataID: "copy"}})
			return err
		}},
		{"import", func(ctx context.Context) error {
			_, err := s.ImportContext(ctx, []ImportEntry{{NamespaceID: "public", GroupName: "G", DataID: "app", Content: "after"}}, "OVERWRITE")
			return err
		}},
		{"batch", func(ctx context.Context) error {
			return s.PublishBatchContext(ctx, []PublishRequest{configRequest("app", "after")})
		}},
		{"restore", func(ctx context.Context) error { return s.RestoreContext(ctx, snapshot) }},
		{"remote", func(ctx context.Context) error {
			return s.ApplyRemotePublishContext(ctx, configRequest("app", "after"))
		}},
	}
	for _, tt := range tests {
		if !t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tt.run(ctx) }()
			select {
			case <-observed.entered:
			case err := <-done:
				t.Fatalf("returned before reaching the blocked backend: %v", err)
			case <-time.After(5 * time.Second):
				releaseLock()
				t.Fatal("operation did not reach the backend")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) || !errors.Is(err, store.ErrStateUnavailable) {
					t.Fatalf("canceled operation returned %v", err)
				}
			case <-time.After(5 * time.Second):
				releaseLock()
				t.Fatal("operation ignored cancellation while waiting for the file lock")
			}
		}) {
			return
		}
	}
	observed.entered = nil
	if !bytes.Equal(beforeMemory, configMemoryJSON(t, s)) || pushes.Load() != 0 || syncs.Load() != 0 {
		t.Fatal("cancellation changed local config state or emitted notifications")
	}
	if listeners := s.ListenersByConfig("public", "G", "app"); len(listeners) != 0 {
		t.Fatal("canceled authoritative listen registered a listener")
	}
	releaseLock()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("file lock holder did not finish")
	}
	after, err := backend.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if before.Revision != after.Revision || !bytes.Equal(before.Data, after.Data) {
		t.Fatal("canceled operations changed the committed state")
	}
}

type heldConfigStore struct {
	store.StateStore
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (s *heldConfigStore) Update(ctx context.Context, change func(store.State) (json.RawMessage, error)) (store.State, error) {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return store.State{}, ctx.Err()
		}
	}
	return s.StateStore.Update(ctx, change)
}

type observedDoneContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *observedDoneContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestStateContextCancellationWhileWriterQueued(t *testing.T) {
	backend := &heldConfigStore{StateStore: &casConfigStore{}, entered: make(chan struct{}), release: make(chan struct{})}
	s := attachedConfig(t, backend, true)
	var once sync.Once
	release := func() { once.Do(func() { close(backend.release) }) }
	t.Cleanup(release)
	first := make(chan error, 1)
	go func() { first <- s.PublishContext(context.Background(), configRequest("first", "one")) }()
	select {
	case <-backend.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first writer did not enter the backend")
	}

	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := &observedDoneContext{Context: base, waiting: make(chan struct{})}
	second := make(chan error, 1)
	go func() { second <- s.PublishContext(ctx, configRequest("second", "two")) }()
	select {
	case <-ctx.waiting: // The second request reached the contended local write lock.
	case <-time.After(5 * time.Second):
		t.Fatal("second writer did not reach its cancellable wait")
	}
	cancel()
	select {
	case err := <-second:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("queued writer: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued writer waited for another request's backend I/O after cancellation")
	}
	if backend.calls.Load() != 1 {
		t.Fatal("canceled queued writer entered the backend")
	}
	release()
	select {
	case err := <-first:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first writer did not finish")
	}
	if _, err := s.Get("public", "G", "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("public", "G", "second"); !errors.Is(err, ErrConfigNotFound) {
		t.Fatalf("canceled queued writer persisted content: %v", err)
	}
}

func TestCanceledContextDoesNotChangeMemoryService(t *testing.T) {
	s := NewService()
	t.Cleanup(s.Stop)
	publishConfig(t, s, "app", "before")
	before := configMemoryJSON(t, s)
	snapshot, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, run := range map[string]func() error{
		"publish": func() error { return s.PublishContext(ctx, configRequest("app", "after")) },
		"delete":  func() error { return s.DeleteContext(ctx, "public", "G", "app") },
		"batch":   func() error { return s.PublishBatchContext(ctx, []PublishRequest{configRequest("app", "after")}) },
		"restore": func() error { return s.RestoreContext(ctx, snapshot) },
	} {
		if err := run(); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if !bytes.Equal(before, configMemoryJSON(t, s)) {
		t.Fatal("already canceled context changed the memory service")
	}
}
