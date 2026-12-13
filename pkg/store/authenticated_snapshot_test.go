package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAuthenticatedSnapshotSurvivesStaleLegacySidecar(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "snapshot.json")
	p, fake, client, cleanup := newTestPersistence(t, path)
	defer cleanup()
	fake.setData("old state")
	if err := p.Save(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("snapshot-sidecar-migration-key")
	if err := writeHMACFile(path, key, old); err != nil {
		t.Fatal(err)
	}
	p.SetHMACKey(key)
	fake.setData("new confirmed state")
	if err := p.Save(ctx); err != nil {
		t.Fatal(err)
	}
	// The old sidecar intentionally remains. One atomic replacement contains
	// both the new payload and its tag; no second replacement is needed.
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	fake.setData(nil)
	if err := p.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.data != "new confirmed state" {
		t.Fatalf("restored %v", fake.data)
	}
}

func TestAuthenticatedSnapshotRejectsWrongOrMissingKeyFromRedis(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, fake, client, cleanup := newTestPersistence(t, "")
	defer cleanup()
	p.SetHMACKey([]byte("correct-authentication-key"))
	fake.setData("saved")
	if err := p.Save(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := client.Get(ctx, snapshotKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range [][]byte{nil, []byte("wrong-key")} {
		p.SetHMACKey(key)
		fake.setData("unchanged")
		err := p.Load(ctx)
		if !errors.Is(err, ErrSnapshotTampered) && !errors.Is(err, ErrSnapshotAuthenticationKeyRequired) {
			t.Fatalf("load with invalid key: %v", err)
		}
		if fake.data != "unchanged" {
			t.Fatal("failed authentication changed service state")
		}
		after, err := client.Get(ctx, snapshotKey).Result()
		if err != nil || after != before {
			t.Fatal("failed authentication rewrote Redis")
		}
	}
}

func TestAuthenticatedSnapshotChecksPayloadAndVersion(t *testing.T) {
	t.Parallel()
	p := NewRedisPersistence(nil, nil, "")
	p.SetHMACKey([]byte("envelope-key"))
	data, err := p.authenticateSnapshot([]byte(`{"version":"gonacos/v1","services":{"secret":"value"}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*authenticatedSnapshot){
		func(e *authenticatedSnapshot) {
			e.Payload = json.RawMessage(`{"version":"gonacos/v1","services":{"secret":"changed"}}`)
		},
		func(e *authenticatedSnapshot) { e.Version = "gonacos/authenticated-snapshot/v2" },
		func(e *authenticatedSnapshot) { e.HMAC = "00" },
	} {
		var env authenticatedSnapshot
		if err := json.Unmarshal(data, &env); err != nil {
			t.Fatal(err)
		}
		mutate(&env)
		bad, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := p.unwrapSnapshot(bad); !errors.Is(err, ErrSnapshotTampered) {
			t.Fatalf("tampered record accepted: %v", err)
		}
	}
}
