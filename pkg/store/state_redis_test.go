package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func stateIncrement(current State) (json.RawMessage, error) {
	var count int
	if err := json.Unmarshal(current.Data, &count); err != nil {
		return nil, err
	}
	return json.Marshal(count + 1)
}

func TestRedisStateConcurrentInitialize(t *testing.T) {
	server := miniredis.RunT(t)
	const workers = 12
	stores := make([]StateStore, workers)
	for i := range stores {
		var err error
		stores[i], err = NewRedisStateStore(stateTestRedisClient(t, server), "shared", stateTestOptions())
		if err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	results := make(chan State, workers)
	failures := make(chan error, workers)
	var group sync.WaitGroup
	for i, store := range stores {
		group.Add(1)
		go func(i int, store StateStore) {
			defer group.Done()
			<-start
			seed, _ := json.Marshal(i)
			state, err := store.Initialize(context.Background(), seed)
			if err != nil {
				failures <- err
				return
			}
			results <- state
		}(i, store)
	}
	close(start)
	group.Wait()
	close(results)
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	var winner State
	for state := range results {
		if winner.Revision == 0 {
			winner = state
		}
		if state.Revision != 1 || !bytes.Equal(state.Data, winner.Data) {
			t.Fatal("competing initializers overwrote the winning state")
		}
	}
	if winner.Revision != 1 {
		t.Fatal("no initializer succeeded")
	}
}

func TestRedisStateConcurrentUpdates(t *testing.T) {
	server := miniredis.RunT(t)
	const workers, changes = 8, 20
	stores := make([]StateStore, workers)
	for i := range stores {
		var err error
		stores[i], err = NewRedisStateStore(stateTestRedisClient(t, server), "counter", stateTestOptions())
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if _, err := stores[0].Initialize(ctx, json.RawMessage("0")); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	failures := make(chan error, workers)
	var group sync.WaitGroup
	for _, store := range stores {
		group.Add(1)
		go func(store StateStore) {
			defer group.Done()
			<-start
			for range changes {
				if _, err := store.Update(ctx, stateIncrement); err != nil {
					failures <- err
					return
				}
			}
		}(store)
	}
	close(start)
	group.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	for _, store := range stores {
		state, err := store.Load(ctx)
		var count int
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(state.Data, &count); err != nil {
			t.Fatal(err)
		}
		if count != workers*changes || state.Revision != workers*changes+1 {
			t.Fatalf("lost committed updates: value=%d revision=%d", count, state.Revision)
		}
	}
}

func TestRedisStateUnavailableAndReconnect(t *testing.T) {
	server := miniredis.RunT(t)
	client := stateTestRedisClient(t, server)
	store, err := NewRedisStateStore(client, "state", stateTestOptions())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	seed := json.RawMessage("{\"value\":\"original\"}")
	if _, err := store.Initialize(ctx, seed); err != nil {
		t.Fatal(err)
	}
	server.SetError("LOADING state-test-secret")
	if _, err := store.Load(ctx); !errors.Is(err, ErrStateUnavailable) || strings.Contains(err.Error(), "state-test-secret") {
		t.Fatalf("read did not report a safe storage failure: %v", err)
	}
	called := false
	if _, err := store.Update(ctx, func(State) (json.RawMessage, error) {
		called = true
		return json.RawMessage("{}"), nil
	}); !errors.Is(err, ErrStateUnavailable) || called {
		t.Fatal("unavailable store invoked the update callback")
	}
	server.SetError("")
	server.Close()
	deadline, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if _, err := store.Load(deadline); !errors.Is(err, ErrStateUnavailable) {
		t.Fatalf("disconnected Redis was accepted: %v", err)
	}
	if err := server.Restart(); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(ctx)
	if err != nil || loaded.Revision != 1 || !bytes.Equal(loaded.Data, seed) {
		t.Fatalf("reconnection did not load the persisted state: %v", err)
	}
	if _, err := store.Update(ctx, func(State) (json.RawMessage, error) { return json.RawMessage("{}"), nil }); err != nil {
		t.Fatalf("write after reconnection: %v", err)
	}
}

type stateLostReplyHook struct {
	armed atomic.Bool
}

func (h *stateLostReplyHook) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (h *stateLostReplyHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return next
}

func (h *stateLostReplyHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, commands []redis.Cmder) error {
		err := next(ctx, commands)
		if err == nil && h.armed.CompareAndSwap(true, false) {
			// Redis has executed the transaction. Simulate its confirmation
			// becoming unavailable to the caller.
			return io.ErrUnexpectedEOF
		}
		return err
	}
}

func TestRedisStateUncertainCommitDoesNotReplay(t *testing.T) {
	server := miniredis.RunT(t)
	client := stateTestRedisClient(t, server)
	hook := &stateLostReplyHook{}
	client.AddHook(hook)
	store, err := NewRedisStateStore(client, "state", stateTestOptions())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := store.Initialize(ctx, json.RawMessage("0")); err != nil {
		t.Fatal(err)
	}
	hook.armed.Store(true)
	calls := 0
	_, err = store.Update(ctx, func(current State) (json.RawMessage, error) {
		calls++
		return stateIncrement(current)
	})
	if !errors.Is(err, ErrStateCommitUncertain) || !errors.Is(err, ErrStateUnavailable) || calls != 1 {
		t.Fatalf("uncertain commit was lost or replayed: error=%v calls=%d", err, calls)
	}
	state, err := store.Load(ctx)
	if err != nil || state.Revision != 2 || string(state.Data) != "1" {
		t.Fatalf("cannot resolve the committed result by loading: %v", err)
	}
	state, err = store.Update(ctx, stateIncrement)
	if err != nil || state.Revision != 3 || string(state.Data) != "2" {
		t.Fatalf("next explicit update did not use committed state: %v", err)
	}
	calls = 0
	_, err = store.Update(ctx, func(State) (json.RawMessage, error) {
		calls++
		return nil, redis.TxFailedErr
	})
	if err != redis.TxFailedErr || calls != 1 {
		t.Fatal("a business callback error was mistaken for a WATCH conflict")
	}
}

func TestRedisStateRejectsCorruptOrWrongType(t *testing.T) {
	server := miniredis.RunT(t)
	client := stateTestRedisClient(t, server)
	store, err := NewRedisStateStore(client, "state", stateTestOptions())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, wrongType := range []bool{false, true} {
		if err := client.Del(ctx, "state").Err(); err != nil {
			t.Fatal(err)
		}
		if wrongType {
			err = client.LPush(ctx, "state", "invalid-state").Err()
		} else {
			err = client.Set(ctx, "state", "invalid-state", 0).Err()
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Load(ctx); !errors.Is(err, ErrStateCorrupt) {
			t.Fatalf("invalid storage accepted: %v", err)
		}
		if _, err := store.Initialize(ctx, json.RawMessage("{}")); !errors.Is(err, ErrStateCorrupt) {
			t.Fatalf("Initialize replaced corrupt state: %v", err)
		}
		if _, err := store.Update(ctx, stateIncrement); !errors.Is(err, ErrStateCorrupt) {
			t.Fatalf("Update replaced corrupt state: %v", err)
		}
	}
}

func TestRedisStateRequiresTransactionSafeClient(t *testing.T) {
	for _, opts := range []*redis.Options{
		{},
		{ContextTimeoutEnabled: true},
		{MaxRetries: -1},
		{ContextTimeoutEnabled: true, MaxRetries: 1},
	} {
		client := redis.NewClient(opts)
		if _, err := NewRedisStateStore(client, "state", stateTestOptions()); err == nil {
			t.Error("accepted automatic retries or ignored context deadlines")
		}
		_ = client.Close()
	}
	client := redis.NewClient(&redis.Options{ContextTimeoutEnabled: true, MaxRetries: -1})
	defer client.Close()
	if client.Options().MaxRetries != 0 {
		t.Fatal("go-redis no longer normalizes disabled retries as expected")
	}
	if _, err := NewRedisStateStore(client, "state", stateTestOptions()); err != nil {
		t.Fatal(err)
	}
}

func TestRedisStateHonorsNetworkDeadline(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	finished := make(chan struct{})
	defer func() {
		close(release)
		_ = listener.Close()
		<-finished
	}()
	go func() {
		defer close(finished)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		<-release // Accept TCP, but never answer the Redis handshake.
	}()
	client := redis.NewClient(&redis.Options{
		Addr: listener.Addr().String(), ContextTimeoutEnabled: true, MaxRetries: -1,
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
	})
	defer client.Close()
	store, err := NewRedisStateStore(client, "state", stateTestOptions())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = store.Load(ctx)
	if !errors.Is(err, ErrStateUnavailable) {
		t.Fatalf("unresponsive Redis did not return a storage failure: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("request ignored its deadline and waited for the socket timeout")
	}
}
