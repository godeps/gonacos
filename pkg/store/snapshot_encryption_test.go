package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/redis/go-redis/v9"
)

func snapshotTestKey() []byte { return bytes.Repeat([]byte{0x42}, 32) }

func TestSetEncryptionKeyValidationAndOwnership(t *testing.T) {
	t.Parallel()
	p := NewRedisPersistence(nil, nil, "")
	key := snapshotTestKey()
	if err := p.SetEncryptionKey(key); err != nil {
		t.Fatal(err)
	}
	key[0] ^= 0xff
	for _, size := range []int{0, 16, 24, 31, 33, 64} {
		if err := p.SetEncryptionKey(make([]byte, size)); !errors.Is(err, ErrInvalidSnapshotEncryptionKey) {
			t.Errorf("key size %d: got %v", size, err)
		}
	}
	// Neither a caller mutation nor an invalid replacement may change the key.
	data, err := p.encryptSnapshot([]byte("original key still in use"))
	if err != nil {
		t.Fatal(err)
	}
	reader := NewRedisPersistence(nil, nil, "")
	if err := reader.SetEncryptionKey(snapshotTestKey()); err != nil {
		t.Fatal(err)
	}
	got, err := reader.decryptSnapshot(data)
	if err != nil || string(got) != "original key still in use" {
		t.Fatalf("key ownership: value=%q, error=%v", got, err)
	}
}

func TestSnapshotEncryptionUsesFreshNonce(t *testing.T) {
	t.Parallel()
	p := NewRedisPersistence(nil, nil, "")
	if err := p.SetEncryptionKey(snapshotTestKey()); err != nil {
		t.Fatal(err)
	}
	first, err := p.encryptSnapshot([]byte("identical snapshot bytes"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.encryptSnapshot([]byte("identical snapshot bytes"))
	if err != nil {
		t.Fatal(err)
	}
	var a, b encryptedSnapshot
	if err := json.Unmarshal(first, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second, &b); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a.Nonce, b.Nonce) || bytes.Equal(a.Ciphertext, b.Ciphertext) {
		t.Fatal("repeated encryption reused its nonce or ciphertext")
	}
}

func TestRedisPersistence_EncryptedRedisAndDiskRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dumpPath := filepath.Join(t.TempDir(), "snapshot.json")
	p, fake, client, cleanup := newTestPersistence(t, dumpPath)
	defer cleanup()
	if err := p.SetEncryptionKey(snapshotTestKey()); err != nil {
		t.Fatal(err)
	}
	hmacKey := []byte("independent snapshot HMAC test key")
	p.SetHMACKey(hmacKey)
	const secret = "api-secret-must-never-appear-in-stored-snapshot"
	fake.setData(map[string]string{"PROVIDER_TOKEN": secret})
	if err := p.Save(ctx); err != nil {
		t.Fatal(err)
	}
	stored, err := client.Get(ctx, snapshotKey).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	disk, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, disk) {
		t.Fatal("Redis and disk must contain exactly the same encrypted bytes")
	}
	if bytes.Contains(stored, []byte(secret)) || bytes.Contains(stored, []byte("PROVIDER_TOKEN")) {
		t.Fatal("persisted snapshot contains plaintext secret data")
	}
	payload, authenticated, err := p.unwrapSnapshot(stored)
	if err != nil || !authenticated || !bytes.Contains(payload, []byte(encryptedSnapshotVersion)) {
		t.Fatalf("inline HMAC must protect the encrypted payload: %v", err)
	}
	if _, err := os.Stat(hmacFilePath(dumpPath)); !os.IsNotExist(err) {
		t.Fatal("encrypted snapshot requires a separate HMAC write")
	}

	for _, source := range []string{"redis", "disk"} {
		if source == "disk" {
			if err := client.FlushDB(ctx).Err(); err != nil {
				t.Fatal(err)
			}
		}
		fake.setData(nil)
		if err := p.Load(ctx); err != nil {
			t.Fatalf("load from %s: %v", source, err)
		}
		got, ok := fake.data.(map[string]any)
		if !ok || got["PROVIDER_TOKEN"] != secret {
			t.Fatalf("load from %s did not restore the secret", source)
		}
		restoredBytes, err := client.Get(ctx, snapshotKey).Bytes()
		if err != nil || !bytes.Equal(restoredBytes, stored) {
			t.Fatalf("load from %s rewrote ciphertext as plaintext: %v", source, err)
		}
	}

	// HMAC validation remains independent of GCM and runs on disk ciphertext.
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	disk[len(disk)-1] ^= 1
	if err := os.WriteFile(dumpPath, disk, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.Load(ctx); !errors.Is(err, ErrSnapshotTampered) {
		t.Fatalf("tampered encrypted dump with HMAC: %v", err)
	}
}

func TestRedisPersistence_EncryptedLoadRejectsInvalidState(t *testing.T) {
	t.Parallel()
	producer := NewRedisPersistence(nil, nil, "")
	if err := producer.SetEncryptionKey(snapshotTestKey()); err != nil {
		t.Fatal(err)
	}
	valid, err := producer.encryptSnapshot([]byte(`{"version":"gonacos/v1","services":{"fake":"secret"}}`))
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(fn func(*encryptedSnapshot)) func([]byte) []byte {
		return func(data []byte) []byte {
			var env encryptedSnapshot
			if err := json.Unmarshal(data, &env); err != nil {
				t.Fatal(err)
			}
			fn(&env)
			result, err := json.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
	}
	tests := []struct {
		name   string
		key    []byte
		change func([]byte) []byte
		want   error
	}{
		{name: "missing_key", want: ErrSnapshotEncryptionKeyRequired},
		{name: "wrong_key", key: bytes.Repeat([]byte{0x99}, 32), want: ErrSnapshotDecryptionFailed},
		{name: "modified_ciphertext", key: snapshotTestKey(), change: mutate(func(e *encryptedSnapshot) { e.Ciphertext[0] ^= 1 }), want: ErrSnapshotDecryptionFailed},
		{name: "modified_nonce", key: snapshotTestKey(), change: mutate(func(e *encryptedSnapshot) { e.Nonce[0] ^= 1 }), want: ErrSnapshotDecryptionFailed},
		{name: "unknown_version", key: snapshotTestKey(), change: mutate(func(e *encryptedSnapshot) { e.Version = "gonacos/encrypted-snapshot/v99" }), want: ErrInvalidEncryptedSnapshot},
		{name: "unknown_algorithm", key: snapshotTestKey(), change: mutate(func(e *encryptedSnapshot) { e.Algorithm = "AES-128-GCM" }), want: ErrInvalidEncryptedSnapshot},
		{name: "short_nonce", key: snapshotTestKey(), change: mutate(func(e *encryptedSnapshot) { e.Nonce = e.Nonce[:1] }), want: ErrInvalidEncryptedSnapshot},
		{name: "short_ciphertext", key: snapshotTestKey(), change: mutate(func(e *encryptedSnapshot) { e.Ciphertext = e.Ciphertext[:1] }), want: ErrInvalidEncryptedSnapshot},
		{name: "truncated_json", key: snapshotTestKey(), change: func(b []byte) []byte { return b[:len(b)/2] }, want: ErrInvalidEncryptedSnapshot},
		{name: "empty_blob", change: func([]byte) []byte { return []byte{} }, want: ErrInvalidEncryptedSnapshot},
		{name: "null_blob", change: func([]byte) []byte { return []byte("null") }, want: ErrInvalidEncryptedSnapshot},
		{name: "missing_fields", key: snapshotTestKey(), change: func([]byte) []byte { return []byte(`{"version":"gonacos/encrypted-snapshot/v1"}`) }, want: ErrInvalidEncryptedSnapshot},
		{name: "invalid_base64", key: snapshotTestKey(), change: func([]byte) []byte {
			return []byte(`{"version":"gonacos/encrypted-snapshot/v1","algorithm":"AES-256-GCM","nonce":"!!!","ciphertext":"!!!"}`)
		}, want: ErrInvalidEncryptedSnapshot},
	}
	for _, source := range []string{"redis", "disk"} {
		for _, tc := range tests {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				dumpPath := ""
				if source == "disk" {
					dumpPath = filepath.Join(t.TempDir(), "snapshot.json")
				}
				p, fake, client, cleanup := newTestPersistence(t, dumpPath)
				defer cleanup()
				if tc.key != nil {
					if err := p.SetEncryptionKey(tc.key); err != nil {
						t.Fatal(err)
					}
				}
				data := bytes.Clone(valid)
				if tc.change != nil {
					data = tc.change(data)
				}
				if source == "disk" {
					if err := os.WriteFile(dumpPath, data, 0o600); err != nil {
						t.Fatal(err)
					}
				} else if err := client.Set(ctx, snapshotKey, data, 0).Err(); err != nil {
					t.Fatal(err)
				}
				fake.setData("unchanged")
				if err := p.Load(ctx); !errors.Is(err, tc.want) {
					t.Fatalf("Load = %v, want %v", err, tc.want)
				}
				if fake.data != "unchanged" {
					t.Fatal("failed Load changed service state")
				}
				if source == "disk" {
					if err := client.Get(ctx, snapshotKey).Err(); err != redis.Nil {
						t.Fatalf("failed disk Load populated Redis: %v", err)
					}
					got, err := os.ReadFile(dumpPath)
					if err != nil || !bytes.Equal(got, data) {
						t.Fatalf("failed disk Load changed stored data: %v", err)
					}
				} else {
					got, err := client.Get(ctx, snapshotKey).Bytes()
					if err != nil || !bytes.Equal(got, data) {
						t.Fatalf("failed Redis Load changed stored data: %v", err)
					}
				}
			})
		}
	}
}

func TestRedisPersistence_PlaintextMigrationKeepsHistoricalBackup(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"redis", "disk"} {
		t.Run(source, func(t *testing.T) {
			ctx := context.Background()
			dumpPath := filepath.Join(t.TempDir(), "snapshot.json")
			p, fake, client, cleanup := newTestPersistence(t, dumpPath)
			defer cleanup()
			p.SetBackupCount(1)
			const secret = "legacy-secret-for-migration"
			fake.setData(secret)
			if err := p.Save(ctx); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(dumpPath)
			if err != nil || !bytes.Contains(before, []byte(secret)) {
				t.Fatalf("expected legacy plaintext: %v", err)
			}
			if source == "disk" {
				if err := client.FlushDB(ctx).Err(); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.SetEncryptionKey(snapshotTestKey()); err != nil {
				t.Fatal(err)
			}
			fake.setData(nil)
			if err := p.Load(ctx); err != nil || fake.data != secret {
				t.Fatalf("load legacy plaintext with key: %v", err)
			}
			if err := p.Save(ctx); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(dumpPath)
			if err != nil || bytes.Contains(after, []byte(secret)) {
				t.Fatalf("migration did not encrypt current dump: %v", err)
			}
			stored, err := client.Get(ctx, snapshotKey).Bytes()
			if err != nil || !bytes.Equal(stored, after) {
				t.Fatalf("migration did not encrypt Redis snapshot: %v", err)
			}
			backup, err := os.ReadFile(dumpPath + ".1")
			if err != nil || !bytes.Equal(backup, before) {
				t.Fatalf("historical backup changed during migration: %v", err)
			}

			// Encryption only wraps persistence. Coordinator exports keep the
			// established Envelope format for existing backup/restore callers.
			env, err := p.coord.Snapshot()
			if err != nil || env.Version != EnvelopeVersion || env.Services["fake"] != secret {
				t.Fatalf("Coordinator export format changed: %v", err)
			}
		})
	}
}

func TestRedisPersistence_EncryptedRotatedBackupRestores(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dumpPath := filepath.Join(t.TempDir(), "snapshot.json")
	p, fake, _, cleanup := newTestPersistence(t, dumpPath)
	defer cleanup()
	p.SetBackupCount(1)
	if err := p.SetEncryptionKey(snapshotTestKey()); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"prior-secret", "current-secret"} {
		fake.setData(value)
		if err := p.Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	backup, err := os.ReadFile(dumpPath + ".1")
	if err != nil || bytes.Contains(backup, []byte("prior-secret")) {
		t.Fatalf("rotated encrypted backup exposed plaintext: %v", err)
	}
	restored, restoredFake, _, closeRestored := newTestPersistence(t, dumpPath+".1")
	defer closeRestored()
	if err := restored.SetEncryptionKey(snapshotTestKey()); err != nil {
		t.Fatal(err)
	}
	if err := restored.Load(ctx); err != nil || restoredFake.data != "prior-secret" {
		t.Fatalf("restore encrypted backup: %v", err)
	}
}
