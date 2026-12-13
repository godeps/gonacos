package store

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestAuthenticatedSnapshotPreservesSerializedPayloadBytes(t *testing.T) {
	persistence := NewRedisPersistence(nil, nil, "")
	persistence.SetHMACKey([]byte("serialization-test-key"))
	input := []byte("{\n \"version\": \"gonacos/v1\", \"services\": {\"value\": \"<>&\u2028\u2029\"} \n}\n")
	stored, err := persistence.authenticateSnapshot(input)
	if err != nil {
		t.Fatal(err)
	}
	payload, authenticated, err := persistence.unwrapSnapshot(stored)
	if err != nil || !authenticated {
		t.Fatalf("stored payload no longer matches its HMAC: %v", err)
	}
	want, err := json.Marshal(json.RawMessage(input))
	if err != nil || !bytes.Equal(payload, want) {
		t.Fatal("authenticated bytes differ from the actual JSON serialization")
	}
	var decoded Envelope
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Services["value"] != "<>&\u2028\u2029" {
		t.Fatal("serialization changed the configuration value")
	}
}

func TestAuthenticatedSnapshotMigratesLegacySidecar(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		name := "plaintext"
		if encrypted {
			name = "encrypted"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "snapshot.json")
			persistence, fake, client, cleanup := newTestPersistence(t, path)
			defer cleanup()
			if encrypted {
				if err := persistence.SetEncryptionKey(snapshotTestKey()); err != nil {
					t.Fatal(err)
				}
			}
			ctx := context.Background()
			want := "legacy <>&\u2028\u2029"
			fake.setData(want)
			if err := persistence.Save(ctx); err != nil {
				t.Fatal(err)
			}
			legacy, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			key := []byte("legacy-migration-test-key")
			if err := writeHMACFile(path, key, legacy); err != nil {
				t.Fatal(err)
			}
			sidecar, err := os.ReadFile(hmacFilePath(path))
			if err != nil {
				t.Fatal(err)
			}
			persistence.SetHMACKey(key)
			if err := client.FlushDB(ctx).Err(); err != nil {
				t.Fatal(err)
			}
			fake.setData(nil)
			if err := persistence.Load(ctx); err != nil {
				t.Fatalf("legacy data and its valid sidecar could not be read: %v", err)
			}
			if fake.data != want {
				t.Fatal("legacy snapshot did not restore its configuration")
			}
			if err := persistence.Save(ctx); err != nil {
				t.Fatal(err)
			}
			inline, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, authenticated, err := persistence.unwrapSnapshot(inline); err != nil || !authenticated {
				t.Fatalf("save did not migrate to inline authentication: %v", err)
			}
			after, err := os.ReadFile(hmacFilePath(path))
			if err != nil || !bytes.Equal(sidecar, after) {
				t.Fatal("new save still depends on updating the legacy sidecar")
			}
			if err := client.FlushDB(ctx).Err(); err != nil {
				t.Fatal(err)
			}
			fake.setData(nil)
			if err := persistence.Load(ctx); err != nil || fake.data != want {
				t.Fatalf("inline snapshot did not survive the stale legacy sidecar: %v", err)
			}
		})
	}
}
