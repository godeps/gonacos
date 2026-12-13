package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godeps/gonacos/pkg/store"
)

// casConfigStore models the StateStore retry rules and lets service tests fail
// the commit after the business callback has built a candidate.
type casConfigStore struct {
	mu            sync.Mutex
	state         store.State
	initialized   bool
	loadErr       error
	updateErr     error
	retryOnce     bool
	uncertainOnce bool
	callbacks     int
	afterLoad     func()
}

func cloneConfigState(s store.State) store.State {
	s.Data = append(json.RawMessage(nil), s.Data...)
	return s
}

func (b *casConfigStore) Load(context.Context) (store.State, error) {
	b.mu.Lock()
	if b.loadErr != nil {
		err := b.loadErr
		b.mu.Unlock()
		return store.State{}, err
	}
	if !b.initialized {
		b.mu.Unlock()
		return store.State{}, store.ErrStateNotFound
	}
	result, hook := cloneConfigState(b.state), b.afterLoad
	b.afterLoad = nil
	b.mu.Unlock()
	if hook != nil {
		hook()
	}
	return result, nil
}

func (b *casConfigStore) Initialize(_ context.Context, seed json.RawMessage) (store.State, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.initialized {
		b.state = store.State{Revision: 1, Data: append(json.RawMessage(nil), seed...)}
		b.initialized = true
	}
	return cloneConfigState(b.state), nil
}

func (b *casConfigStore) Update(ctx context.Context, change func(store.State) (json.RawMessage, error)) (store.State, error) {
	for {
		if err := ctx.Err(); err != nil {
			return store.State{}, err
		}
		b.mu.Lock()
		if !b.initialized {
			b.mu.Unlock()
			return store.State{}, store.ErrStateNotFound
		}
		current := cloneConfigState(b.state)
		retry := b.retryOnce
		b.retryOnce = false
		b.mu.Unlock()

		next, err := change(current)
		b.mu.Lock()
		b.callbacks++
		if err != nil {
			b.mu.Unlock()
			return store.State{}, err
		}
		if b.updateErr != nil {
			err = b.updateErr
			b.mu.Unlock()
			return store.State{}, err
		}
		if retry || b.state.Revision != current.Revision {
			b.mu.Unlock()
			continue
		}
		if !bytes.Equal(next, b.state.Data) {
			b.state = store.State{Revision: current.Revision + 1, Data: append(json.RawMessage(nil), next...)}
		}
		result := cloneConfigState(b.state)
		if b.uncertainOnce {
			b.uncertainOnce = false
			b.mu.Unlock()
			return store.State{}, store.ErrStateCommitUncertain
		}
		b.mu.Unlock()
		return result, nil
	}
}

func (b *casConfigStore) failLoad(err error) {
	b.mu.Lock()
	b.loadErr = err
	b.mu.Unlock()
}

func (b *casConfigStore) failUpdate(err error) {
	b.mu.Lock()
	b.updateErr = err
	b.mu.Unlock()
}

func attachedConfig(t *testing.T, b store.StateStore, initialize bool) *Service {
	t.Helper()
	s := NewService()
	t.Cleanup(s.Stop)
	if err := s.AttachStateStore(context.Background(), b, initialize); err != nil {
		t.Fatal(err)
	}
	return s
}

func configRequest(id, content string) PublishRequest {
	return PublishRequest{NamespaceID: "public", GroupName: "G", DataID: id, Content: content}
}

func publishConfig(t *testing.T, s *Service, id, content string) {
	t.Helper()
	if err := s.Publish(configRequest(id, content)); err != nil {
		t.Fatal(err)
	}
}

func configMemoryJSON(t *testing.T, s *Service) []byte {
	t.Helper()
	snap, err := s.snapshotMemory()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertConfig(t *testing.T, s *Service, id, content string) {
	t.Helper()
	item, err := s.Get("public", "G", id)
	if err != nil || item.Content != content {
		t.Fatalf("Get(%q) = content %q, error %v; want %q", id, item.Content, err, content)
	}
}

func TestStateCommitBeforeVisibilityAndNotifications(t *testing.T) {
	b := &casConfigStore{}
	s := attachedConfig(t, b, true)
	publishConfig(t, s, "app", "old")
	before := configMemoryJSON(t, s)
	s.TrackListener("10.0.0.1", "public", "G", "app", "client-md5")
	var syncs, pushes atomic.Int32
	s.SetSyncFunc(func(_ string, _ []byte) error {
		syncs.Add(1)
		committed, err := b.Load(context.Background())
		if err != nil || !bytes.Contains(committed.Data, []byte(`"content":"new"`)) {
			t.Errorf("notification before committed state: %s %v", committed.Data, err)
		}
		return nil
	})
	s.SetPushFunc(func(ns, group, id string) {
		pushes.Add(1)
		// Real push handlers read the service. No service or transaction lock
		// may be held while delivering this callback.
		if item, err := s.Get(ns, group, id); err != nil || item.Content != "new" {
			t.Errorf("callback cannot read committed content: %+v %v", item, err)
		}
	})
	b.failUpdate(errors.New("backend credential: do-not-disclose"))
	for _, mutation := range []func() error{
		func() error { return s.Publish(configRequest("app", "new")) },
		func() error { return s.Delete("public", "G", "app") },
		func() error { return s.UpdateMetadata("public", "G", "app", "new description", "tag") },
		func() error { return s.UpdateCapacity("public", "G", 1, 1, 1, 1) },
	} {
		err := mutation()
		if !errors.Is(err, store.ErrStateUnavailable) || strings.Contains(err.Error(), "do-not-disclose") {
			t.Fatalf("storage failure was not safely propagated: %v", err)
		}
		if !bytes.Equal(before, configMemoryJSON(t, s)) {
			t.Fatal("failed commit changed live config/history/counters/capacity")
		}
	}
	if syncs.Load() != 0 || pushes.Load() != 0 {
		t.Fatalf("failed commits notified: sync=%d push=%d", syncs.Load(), pushes.Load())
	}
	b.failUpdate(nil)
	publishConfig(t, s, "app", "new")
	if syncs.Load() != 1 || pushes.Load() != 1 {
		t.Fatalf("commit notifications: sync=%d push=%d", syncs.Load(), pushes.Load())
	}
	if s.ListenersByConfig("public", "G", "app")["10.0.0.1"] != "client-md5" {
		t.Fatal("committed state replaced listeners")
	}
	restarted := attachedConfig(t, b, false)
	assertConfig(t, restarted, "app", "new")
}

func TestStateReadsReportUnavailable(t *testing.T) {
	b := &casConfigStore{}
	s := attachedConfig(t, b, true)
	publishConfig(t, s, "app", "value")
	b.failLoad(errors.New("unreachable"))
	checks := map[string]func() error{
		"get":              func() error { _, err := s.Get("public", "G", "app"); return err },
		"client":           func() error { _, _, err := s.GetForClient("10.0.0.1", "public", "G", "app"); return err },
		"gray":             func() error { _, err := s.GetGray("public", "G", "app", "beta"); return err },
		"list":             func() error { _, err := s.List("public", "", "", "", 1, 10); return err },
		"search":           func() error { _, err := s.SearchByContent("public", "value", 1, 10); return err },
		"ids":              func() error { _, err := s.GetByIDs("public", []string{"1"}); return err },
		"history-list":     func() error { _, err := s.HistoryList("public", "G", "app", 1, 10); return err },
		"history-detail":   func() error { _, err := s.HistoryDetail("public", "G", "app", "1"); return err },
		"history-previous": func() error { _, err := s.PreviousHistory("public", "G", "app", "1"); return err },
		"capacity":         func() error { _, err := s.GetCapacity("public", "G"); return err },
		"namespace":        func() error { _, err := s.ConfigsByNamespace("public"); return err },
		"snapshot":         func() error { _, err := s.Snapshot(); return err },
		"listen": func() error {
			_, err := s.BatchListenStrict("10.0.0.1", []ConfigListenContext{{Tenant: "public", Group: "G", DataID: "app", Md5: "old"}})
			return err
		},
		"gray-list":       func() error { _, err := s.ListGrayStrict("public", "G", "app", ""); return err },
		"beta-list":       func() error { _, err := s.ListBetaStrict("public"); return err },
		"count":           func() error { _, err := s.CountByNamespaceStrict("public"); return err },
		"counts":          func() error { _, err := s.CountAllByNamespaceStrict(); return err },
		"metrics":         func() error { _, err := s.ClientMetricsStrict("10.0.0.1", "public", "G", "app"); return err },
		"cluster-metrics": func() error { _, err := s.ClusterClientMetricsStrict("10.0.0.1", "public", "G", "app"); return err },
	}
	for name, check := range checks {
		t.Run(name, func(t *testing.T) {
			if err := check(); !errors.Is(err, store.ErrStateUnavailable) {
				t.Fatalf("error = %v; want unavailable", err)
			}
		})
	}
	if len(s.ListenersByConfig("public", "G", "app")) != 0 {
		t.Fatal("failed strict batch listen registered subscriptions")
	}
	b.failLoad(nil)
	assertConfig(t, s, "app", "value")
}

func TestStateAtomicBatchAndRetry(t *testing.T) {
	b := &casConfigStore{}
	s := attachedConfig(t, b, true)
	publishConfig(t, s, "source", "value")
	source, err := s.Get("public", "G", "source")
	if err != nil {
		t.Fatal(err)
	}
	before := configMemoryJSON(t, s)
	var pushes atomic.Int32
	s.SetPushFunc(func(_, _, _ string) { pushes.Add(1) })
	if err := s.PublishBatch([]PublishRequest{configRequest("first", "value"), configRequest("", "bad")}); !errors.Is(err, ErrMissingDataID) {
		t.Fatalf("batch business error = %v", err)
	}
	if result, err := s.Import([]ImportEntry{
		{NamespaceID: "public", GroupName: "G", DataID: "first", Content: "value"},
		{NamespaceID: "public", GroupName: "G", DataID: "", Content: "bad"},
	}, "OVERWRITE"); !errors.Is(err, ErrMissingDataID) || result != (ImportResult{}) {
		t.Fatalf("failed import result = %+v, error = %v", result, err)
	}
	if result, err := s.Clone([]CloneRequest{
		{SourceID: source.ID, TargetNamespace: "public", TargetDataID: "clone"},
		{SourceID: "missing", TargetNamespace: "public", TargetDataID: "bad"},
	}); !errors.Is(err, ErrConfigNotFound) || result != (CloneResult{}) {
		t.Fatalf("failed clone result = %+v, error = %v", result, err)
	}
	if !bytes.Equal(before, configMemoryJSON(t, s)) || pushes.Load() != 0 {
		t.Fatal("failed batch committed or notified partial results")
	}
	b.mu.Lock()
	b.retryOnce = true
	callbacks := b.callbacks
	b.mu.Unlock()
	result, err := s.Import([]ImportEntry{
		{NamespaceID: "public", GroupName: "G", DataID: "a", Content: "a"},
		{NamespaceID: "public", GroupName: "G", DataID: "b", Content: "b"},
	}, "OVERWRITE")
	if err != nil || result.SuccCount != 2 {
		t.Fatalf("retry duplicated import result: %+v %v", result, err)
	}
	b.mu.Lock()
	attempts := b.callbacks - callbacks
	b.mu.Unlock()
	if attempts != 2 || pushes.Load() != 2 {
		t.Fatalf("attempts=%d notifications=%d; want 2 attempts, 2 item notifications", attempts, pushes.Load())
	}
	history, err := s.HistoryList("public", "G", "a", 1, 100)
	if err != nil || history.TotalCount != 1 {
		t.Fatalf("retry duplicated history: %+v %v", history, err)
	}
	fresh := attachedConfig(t, b, false)
	assertConfig(t, fresh, "a", "a")
	assertConfig(t, fresh, "b", "b")
	if _, err := fresh.Get("public", "G", "first"); !errors.Is(err, ErrConfigNotFound) {
		t.Fatal("failed batch persisted its first item")
	}
}

func TestStateRefreshAndRemoteEventsUseCommittedState(t *testing.T) {
	b := &casConfigStore{}
	a := attachedConfig(t, b, true)
	other := attachedConfig(t, b, false)
	var pushes, syncs atomic.Int32
	other.SetPushFunc(func(ns, group, id string) {
		pushes.Add(1)
		_, err := other.Get(ns, group, id)
		if err != nil && !errors.Is(err, ErrConfigNotFound) {
			t.Errorf("refresh push re-entry: %v", err)
		}
	})
	other.SetSyncFunc(func(string, []byte) error { syncs.Add(1); return nil })
	publishConfig(t, a, "app", "current")
	b.failLoad(errors.New("disconnected"))
	if err := other.RefreshState(context.Background()); !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("disconnect refresh: %v", err)
	}
	if pushes.Load() != 0 {
		t.Fatal("failed refresh notified")
	}
	b.failLoad(nil)
	// The pubsub message could have been missed; an ordinary refresh catches up.
	if err := other.RefreshState(context.Background()); err != nil {
		t.Fatal(err)
	}
	if pushes.Load() != 1 || syncs.Load() != 0 {
		t.Fatalf("refresh push=%d sync=%d", pushes.Load(), syncs.Load())
	}
	if err := other.ApplyRemotePublish(configRequest("app", "stale")); err != nil {
		t.Fatal(err)
	}
	assertConfig(t, other, "app", "current")
	if err := a.Delete("public", "G", "app"); err != nil {
		t.Fatal(err)
	}
	if err := other.ApplyRemotePublish(configRequest("app", "stale")); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Get("public", "G", "app"); !errors.Is(err, ErrConfigNotFound) {
		t.Fatalf("old remote publish resurrected deleted config: %v", err)
	}
	publishConfig(t, a, "app", "latest")
	if err := other.ApplyRemoteDelete("public", "G", "app"); err != nil {
		t.Fatal(err)
	}
	assertConfig(t, other, "app", "latest")
	if pushes.Load() != 3 || syncs.Load() != 0 {
		t.Fatalf("remote refresh push=%d sync=%d", pushes.Load(), syncs.Load())
	}
}

func TestStateDelayedRefreshCannotRegressRevision(t *testing.T) {
	b := &casConfigStore{}
	s := attachedConfig(t, b, true)
	publishConfig(t, s, "app", "old")
	captured, release := make(chan struct{}), make(chan struct{})
	b.mu.Lock()
	b.afterLoad = func() { close(captured); <-release }
	b.mu.Unlock()
	refreshed := make(chan error, 1)
	go func() { refreshed <- s.RefreshState(context.Background()) }()
	select {
	case <-captured:
	case <-time.After(5 * time.Second):
		t.Fatal("load did not reach pause")
	}
	publishConfig(t, s, "app", "new")
	close(release)
	select {
	case err := <-refreshed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("refresh blocked")
	}
	item, err := s.getMemory("public", "G", "app")
	if err != nil || item.Content != "new" {
		t.Fatalf("delayed load replaced newer memory: %+v %v", item, err)
	}
}

func TestStateConcurrentServicesRetainEveryCommittedWrite(t *testing.T) {
	b := &casConfigStore{}
	services := []*Service{attachedConfig(t, b, true), attachedConfig(t, b, false)}
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for n := range 40 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			errs <- services[n%len(services)].Publish(configRequest(fmt.Sprintf("item-%02d", n), "value"))
		}(n)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range services {
		count, err := s.CountByNamespaceStrict("public")
		if err != nil || count != 40 {
			t.Fatalf("lost concurrent update: count=%d error=%v", count, err)
		}
	}
	fresh := attachedConfig(t, b, false)
	snap, err := fresh.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	committed := snap.(configSnapshot)
	if committed.NextID != 41 || committed.NextHistoryID != 41 || len(committed.History) != 40 {
		t.Fatalf("retry corrupted counters/history: nextID=%d nextHistory=%d history=%d", committed.NextID, committed.NextHistoryID, len(committed.History))
	}
}

func TestStateMetadataGrayCapacityAndRestoreAreDurable(t *testing.T) {
	b := &casConfigStore{}
	s := attachedConfig(t, b, true)
	publishConfig(t, s, "app", "value")
	if err := s.UpdateMetadata("public", "G", "app", "description", "tag"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateCapacity("public", "G", 7, 4096, 8, 2048); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishBeta(PublishRequest{NamespaceID: "public", GroupName: "G", DataID: "app", Content: "gray", BetaIPs: "10.0.0.1", EncryptedDataKey: "wrapped-key"}); err != nil {
		t.Fatal(err)
	}
	saved, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	fresh := attachedConfig(t, b, false)
	capacity, err := fresh.GetCapacity("public", "G")
	if err != nil || capacity.Quota != 7 || capacity.MaxSize != 4096 || capacity.Usage != 1 {
		t.Fatalf("capacity not persisted: %+v %v", capacity, err)
	}
	item, err := fresh.Get("public", "G", "app")
	if err != nil || item.Desc != "description" || item.ConfigTags != "tag" {
		t.Fatalf("metadata not persisted: %+v %v", item, err)
	}
	gray, err := fresh.GetBeta("public", "G", "app")
	if err != nil || gray.Content != "gray" || gray.EncryptedDataKey != "wrapped-key" {
		t.Fatalf("gray state not persisted: %+v %v", gray, err)
	}
	if err := fresh.DeleteBeta("public", "G", "app"); err != nil {
		t.Fatal(err)
	}
	if err := fresh.DeleteByIDs([]string{item.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("public", "G", "app"); !errors.Is(err, ErrConfigNotFound) {
		t.Fatal("delete by IDs did not persist")
	}
	before := configMemoryJSON(t, fresh)
	b.failUpdate(errors.New("write failed"))
	if err := fresh.Restore(saved); !errors.Is(err, store.ErrStateUnavailable) || !bytes.Equal(before, configMemoryJSON(t, fresh)) {
		t.Fatalf("failed restore changed committed state: %v", err)
	}
	b.failUpdate(nil)
	if err := fresh.Restore(saved); err != nil {
		t.Fatal(err)
	}
	restarted := attachedConfig(t, b, false)
	assertConfig(t, restarted, "app", "value")
	if _, err := restarted.GetBeta("public", "G", "app"); err != nil {
		t.Fatal(err)
	}
}

func TestStateAttachAndSnapshotValidation(t *testing.T) {
	b := &casConfigStore{}
	empty := NewService()
	t.Cleanup(empty.Stop)
	if err := empty.AttachStateStore(context.Background(), b, false); !errors.Is(err, store.ErrStateNotFound) || !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("missing state not reported: %v", err)
	}
	a := attachedConfig(t, b, true)
	publishConfig(t, a, "app", "stored")
	stale := NewService()
	t.Cleanup(stale.Stop)
	publishConfig(t, stale, "app", "seed")
	if err := stale.AttachStateStore(context.Background(), b, true); err != nil {
		t.Fatal(err)
	}
	assertConfig(t, stale, "app", "stored")
	before := configMemoryJSON(t, stale)
	var decoded map[string]any
	if err := json.Unmarshal(before, &decoded); err != nil {
		t.Fatal(err)
	}
	decoded["nextId"] = 1
	if err := stale.ValidateSnapshot(decoded); err == nil {
		t.Fatal("accepted counter that would reuse an existing config ID")
	}
	decoded["nextId"] = 0
	if err := stale.ValidateSnapshot(decoded); err == nil {
		t.Fatal("accepted invalid counter")
	}
	if err := stale.Restore(decoded); err == nil || !bytes.Equal(before, configMemoryJSON(t, stale)) {
		t.Fatal("invalid restore changed state")
	}
	// Old JSON snapshots have no capacity field.
	if err := json.Unmarshal(before, &decoded); err != nil {
		t.Fatal(err)
	}
	delete(decoded, "capacities")
	if err := stale.ValidateSnapshot(decoded); err != nil {
		t.Fatalf("legacy snapshot rejected: %v", err)
	}
	b.mu.Lock()
	b.state.Revision++
	b.state.Data = json.RawMessage(`{"items":[],"nextId":0}`)
	b.mu.Unlock()
	if err := stale.RefreshState(context.Background()); !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("corrupt stored state accepted: %v", err)
	}
	if !bytes.Equal(before, configMemoryJSON(t, stale)) {
		t.Fatal("corrupt stored state replaced memory")
	}
	if candidate := newMemoryService(); candidate.listeners != nil || candidate.syncFunc != nil || candidate.pushFunc != nil {
		t.Fatal("transaction candidate has listener or notification side effects")
	}
}

// A lost acknowledgement must remain an error. The next successful read learns
// the actual committed state and generates its notification once.
func TestStateUncertainCommitIsResolvedByRefresh(t *testing.T) {
	b := &casConfigStore{}
	s := attachedConfig(t, b, true)
	publishConfig(t, s, "app", "old")
	var pushes atomic.Int32
	s.SetPushFunc(func(_, _, _ string) { pushes.Add(1) })
	b.mu.Lock()
	b.uncertainOnce = true
	b.mu.Unlock()
	err := s.Publish(configRequest("app", "new"))
	if !errors.Is(err, store.ErrStateCommitUncertain) || !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("uncertain commit hidden: %v", err)
	}
	cached, err := s.getMemory("public", "G", "app")
	if err != nil || cached.Content != "old" || pushes.Load() != 0 {
		t.Fatalf("unconfirmed state installed or notified: %+v %v push=%d", cached, err, pushes.Load())
	}
	assertConfig(t, s, "app", "new")
	assertConfig(t, s, "app", "new")
	if pushes.Load() != 1 {
		t.Fatalf("confirmed state notification count = %d", pushes.Load())
	}
}

func TestStateRejectsBackendRollbackAndSameRevisionMutation(t *testing.T) {
	b := &casConfigStore{}
	s := attachedConfig(t, b, true)
	publishConfig(t, s, "app", "old")
	old, err := b.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	publishConfig(t, s, "app", "new")
	latest, err := b.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	before := configMemoryJSON(t, s)
	b.mu.Lock()
	b.state = cloneConfigState(old)
	b.mu.Unlock()
	if _, err := s.Get("public", "G", "app"); !errors.Is(err, store.ErrStateUnavailable) || !errors.Is(err, store.ErrStateCorrupt) {
		t.Fatalf("rollback was treated as a cached read: %v", err)
	}
	if err := s.Publish(configRequest("next", "value")); !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("write based on rolled back state succeeded: %v", err)
	}
	b.mu.Lock()
	rolledBack := cloneConfigState(b.state)
	b.state = cloneConfigState(latest)
	b.state.Data = bytes.Replace(b.state.Data, []byte(`"content":"new"`), []byte(`"content":"tampered"`), 1)
	b.mu.Unlock()
	if rolledBack.Revision != old.Revision || !bytes.Equal(rolledBack.Data, old.Data) {
		t.Fatal("rejected rollback write changed the backend")
	}
	if _, err := s.Get("public", "G", "app"); !errors.Is(err, store.ErrStateUnavailable) || !errors.Is(err, store.ErrStateCorrupt) {
		t.Fatalf("same-revision mutation accepted: %v", err)
	}
	if err := s.Publish(configRequest("next", "value")); !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("write based on mutated revision succeeded: %v", err)
	}
	if !bytes.Equal(before, configMemoryJSON(t, s)) {
		t.Fatal("untrusted backend state changed local memory")
	}
	b.mu.Lock()
	b.state = cloneConfigState(latest)
	b.mu.Unlock()
	assertConfig(t, s, "app", "new")
}
