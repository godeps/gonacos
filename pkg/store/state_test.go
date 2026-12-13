package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func stateTestOptions() StateOptions {
	return StateOptions{
		Name:          "test-state",
		EncryptionKey: bytes.Repeat([]byte{7}, 32),
		HMACKey:       []byte("state-test-signing-key"),
	}
}

func stateTestRedisClient(t *testing.T, server *miniredis.Miniredis) *redis.Client {
	t.Helper()
	client := redis.NewClient(&redis.Options{
		Addr: server.Addr(), ContextTimeoutEnabled: true, MaxRetries: -1,
	})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestStateStoreLifecycle(t *testing.T) {
	for _, backend := range []string{"file", "redis"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			var store StateStore
			var remove func() error
			var err error
			if backend == "file" {
				path := filepath.Join(t.TempDir(), "state.json")
				store, err = NewFileStateStore(path, stateTestOptions())
				remove = func() error { return os.Remove(path) }
			} else {
				server := miniredis.RunT(t)
				client := stateTestRedisClient(t, server)
				store, err = NewRedisStateStore(client, "test:state", stateTestOptions())
				remove = func() error { return client.Del(ctx, "test:state").Err() }
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Load(ctx); !errors.Is(err, ErrStateNotFound) {
				t.Fatalf("missing state: %v", err)
			}
			called := false
			if _, err := store.Update(ctx, func(State) (json.RawMessage, error) {
				called = true
				return json.RawMessage("{}"), nil
			}); !errors.Is(err, ErrStateNotFound) || called {
				t.Fatal("Update must not initialize missing state or call the callback")
			}
			seed := json.RawMessage("{ \n \"value\" : \"original\" \n}")
			first, err := store.Initialize(ctx, seed)
			if err != nil || first.Revision != 1 || !bytes.Equal(first.Data, seed) {
				t.Fatalf("initialize did not preserve the JSON bytes: %v", err)
			}
			again, err := store.Initialize(ctx, json.RawMessage("invalid seed is ignored for an existing state"))
			if err != nil || again.Revision != 1 || !bytes.Equal(again.Data, seed) {
				t.Fatal("Initialize overwrote existing state")
			}
			first.Data[0] = 'X'
			loaded, err := store.Load(ctx)
			if err != nil || !bytes.Equal(loaded.Data, seed) {
				t.Fatal("returned state aliases backend-owned data")
			}
			veto := errors.New("business validation rejected update")
			if _, err := store.Update(ctx, func(current State) (json.RawMessage, error) {
				current.Data[0] = 'Y'
				return nil, veto
			}); err != veto {
				t.Fatal("business errors must be returned unchanged")
			}
			loaded, err = store.Load(ctx)
			if err != nil || loaded.Revision != 1 || !bytes.Equal(loaded.Data, seed) {
				t.Fatal("failed callback changed persisted state")
			}
			next := json.RawMessage("{\"value\":\"updated\"}")
			updated, err := store.Update(ctx, func(State) (json.RawMessage, error) { return next, nil })
			if err != nil || updated.Revision != 2 || !bytes.Equal(updated.Data, next) {
				t.Fatalf("update failed: %v", err)
			}
			same, err := store.Update(ctx, func(current State) (json.RawMessage, error) { return current.Data, nil })
			if err != nil || same.Revision != 2 || !bytes.Equal(same.Data, next) {
				t.Fatal("unchanged data unnecessarily changed its revision")
			}
			ctxCanceled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := store.Load(ctxCanceled); !errors.Is(err, ErrStateUnavailable) || !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation lost its category: %v", err)
			}
			ctxCanceled, cancel = context.WithCancel(ctx)
			if _, err := store.Update(ctxCanceled, func(current State) (json.RawMessage, error) {
				cancel()
				return current.Data, nil
			}); !errors.Is(err, ErrStateUnavailable) || !errors.Is(err, context.Canceled) {
				t.Fatalf("callback cancellation was ignored: %v", err)
			}
			if err := remove(); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Update(ctx, func(State) (json.RawMessage, error) { return next, nil }); !errors.Is(err, ErrStateNotFound) {
				t.Fatal("Update recreated a deleted store")
			}
			if _, err := store.Load(ctx); !errors.Is(err, ErrStateNotFound) {
				t.Fatal("missing state was repopulated")
			}
		})
	}
}

func TestStateCodecAuthenticatesRecord(t *testing.T) {
	opts := stateTestOptions()
	codec, err := newStateCodec(opts)
	if err != nil {
		t.Fatal(err)
	}
	state := State{Revision: 7, Data: json.RawMessage("{ \"secret\" : \"state-test-value\" }\n")}
	raw, err := codec.encode(state)
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := codec.encode(state)
	if err != nil || bytes.Equal(raw, raw2) || bytes.Contains(raw, []byte("state-test-value")) {
		t.Fatal("encrypted records must use fresh nonces and hide plaintext")
	}
	got, err := codec.decode(raw)
	if err != nil || got.Revision != 7 || !bytes.Equal(got.Data, state.Data) {
		t.Fatalf("codec did not preserve state bytes: %v", err)
	}
	for _, tc := range []struct {
		name string
		opts StateOptions
	}{
		{"other name", StateOptions{Name: "other", EncryptionKey: opts.EncryptionKey, HMACKey: opts.HMACKey}},
		{"missing encryption key", StateOptions{Name: opts.Name, HMACKey: opts.HMACKey}},
		{"wrong encryption key", StateOptions{Name: opts.Name, EncryptionKey: bytes.Repeat([]byte{8}, 32), HMACKey: opts.HMACKey}},
		{"missing HMAC key", StateOptions{Name: opts.Name, EncryptionKey: opts.EncryptionKey}},
		{"wrong HMAC key", StateOptions{Name: opts.Name, EncryptionKey: opts.EncryptionKey, HMACKey: []byte("other-key")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other, err := newStateCodec(tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := other.decode(raw); !errors.Is(err, ErrStateCorrupt) {
				t.Fatal("record authenticated with incompatible options")
			}
		})
	}
	mutations := []func(*stateRecord){
		func(r *stateRecord) { r.Version = "gonacos/state/v99" },
		func(r *stateRecord) { r.Revision = 0 },
		func(r *stateRecord) { r.Revision++ },
		func(r *stateRecord) { r.Name = "different" },
		func(r *stateRecord) { r.Encoding = "json"; r.Nonce = nil },
		func(r *stateRecord) { r.Payload[0] ^= 1 },
		func(r *stateRecord) { r.Nonce[0] ^= 1 },
		func(r *stateRecord) { r.Checksum = "" },
		func(r *stateRecord) { r.MAC = "" },
	}
	for i, mutate := range mutations {
		var record stateRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			t.Fatal(err)
		}
		mutate(&record)
		broken, _ := json.Marshal(record)
		if _, err := codec.decode(broken); !errors.Is(err, ErrStateCorrupt) {
			t.Errorf("mutation %d was accepted", i)
		}
	}
	for _, broken := range [][]byte{nil, []byte("{}"), []byte("state-test-value"), append(append([]byte(nil), raw...), []byte(" {}")...)} {
		if _, err := codec.decode(broken); !errors.Is(err, ErrStateCorrupt) {
			t.Error("malformed record was accepted")
		}
	}
	plain, _ := newStateCodec(StateOptions{Name: opts.Name})
	plainRaw, _ := plain.encode(state)
	if _, err := codec.decode(plainRaw); !errors.Is(err, ErrStateCorrupt) {
		t.Fatal("authenticated store accepted an unauthenticated downgrade")
	}
}

func TestStateCodecBindsNameInGCM(t *testing.T) {
	opts := StateOptions{Name: "config", EncryptionKey: bytes.Repeat([]byte{4}, 32)}
	codec, _ := newStateCodec(opts)
	raw, _ := codec.encode(State{Revision: 1, Data: json.RawMessage("{}")})
	var record stateRecord
	_ = json.Unmarshal(raw, &record)
	record.Name = "auth"
	// Recompute the public checksum: only authenticated associated data can
	// prevent moving this ciphertext into a store with another logical name.
	canonical, _ := json.Marshal(record.stateRecordBody)
	record.Checksum = stateChecksumForTest(canonical)
	raw, _ = json.Marshal(record)
	opts.Name = "auth"
	other, _ := newStateCodec(opts)
	if _, err := other.decode(raw); !errors.Is(err, ErrStateCorrupt) {
		t.Fatal("ciphertext was accepted under a different logical store name")
	}
}

func stateChecksumForTest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
