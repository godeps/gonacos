package auth

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/godeps/gonacos/pkg/store"
	"github.com/redis/go-redis/v9"
)

func redisAuthBackend(t *testing.T, addr, key string) store.StateStore {
	t.Helper()
	client := redis.NewClient(&redis.Options{
		Addr: addr, ContextTimeoutEnabled: true, MaxRetries: -1,
		DialTimeout: 200 * time.Millisecond, ReadTimeout: 500 * time.Millisecond,
		WriteTimeout: 500 * time.Millisecond, PoolTimeout: time.Second,
	})
	t.Cleanup(func() { _ = client.Close() })
	backend, err := store.NewRedisStateStore(client, key, store.StateOptions{
		Name: "auth", EncryptionKey: []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func TestRedisStateAuthCrossInstanceAndRecovery(t *testing.T) {
	mr := miniredis.RunT(t)
	addr := mr.Addr()
	const key = "gonacos:state:auth"
	a := newStateAuth(t, redisAuthBackend(t, addr, key), true)
	b := newStateAuth(t, redisAuthBackend(t, addr, key), false)
	login := seedStateReader(t, a)
	claims, err := b.VerifyToken(login.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	resource := ConfigResource("prod", "APP", "app.env")
	if err := b.Authorize(claims, resource, "r"); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteRole("reader-role", "reader"); err != nil {
		t.Fatal(err)
	}
	if err := b.Authorize(claims, resource, "r"); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("peer accepted revoked role without Pub/Sub: %v", err)
	}
	if err := a.UpdateUser("reader", "replacement-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.VerifyToken(login.AccessToken); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("peer accepted token for replaced credential: %v", err)
	}
	restarted := newStateAuth(t, redisAuthBackend(t, addr, key), false)
	if _, err := restarted.VerifyToken(login.AccessToken); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("new instance revived old credential: %v", err)
	}
	current, err := restarted.Login("reader", "replacement-password")
	if err != nil {
		t.Fatal(err)
	}
	mr.Close()
	if _, err := b.VerifyToken(current.AccessToken); !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("Redis disconnection used cached credentials: %v", err)
	}
	if err := a.CreateRole("reader-role", "reader"); !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("Redis disconnection accepted permission write: %v", err)
	}
	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteUser("reader"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.VerifyToken(current.AccessToken); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("reconnected peer accepted deleted user: %v", err)
	}
	// Losing the independent key is a storage failure, never a reason to
	// recreate this instance's earlier in-memory identities.
	mr.Del(key)
	if _, err := b.Login("reader", "replacement-password"); !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("missing state reused cached identity: %v", err)
	}
	if _, err := b.CreateUser("replacement", "replacement-password"); !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("missing state was implicitly initialized: %v", err)
	}
}

func TestRedisStateAuthConcurrentChangesArePreserved(t *testing.T) {
	mr := miniredis.RunT(t)
	const key = "gonacos:state:auth-concurrent"
	services := []*Service{
		newStateAuth(t, redisAuthBackend(t, mr.Addr(), key), true),
		newStateAuth(t, redisAuthBackend(t, mr.Addr(), key), false),
		newStateAuth(t, redisAuthBackend(t, mr.Addr(), key), false),
	}
	const users = 18
	errorsCh := make(chan error, users)
	var workers sync.WaitGroup
	for i := range users {
		workers.Go(func() {
			svc := services[i%len(services)]
			user, role := fmt.Sprintf("user-%02d", i), fmt.Sprintf("role-%02d", i)
			if _, err := svc.CreateUser(user, "shared-user-password"); err != nil {
				errorsCh <- err
				return
			}
			if err := svc.CreateRole(role, user); err != nil {
				errorsCh <- err
				return
			}
			errorsCh <- svc.CreatePermission(role, ConfigResource("prod", "APP", user), "rw")
		})
	}
	workers.Wait()
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, svc := range services {
		page, err := svc.ListUsers(1, 100, "", "")
		if err != nil || page.TotalCount != users {
			t.Fatalf("users after concurrent commits=%d err=%v", page.TotalCount, err)
		}
		permissions, err := svc.ListPermissions(1, 100, "", "")
		if err != nil || permissions.TotalCount != users {
			t.Fatalf("permissions after concurrent commits=%d err=%v", permissions.TotalCount, err)
		}
	}
	for i := range users {
		username := fmt.Sprintf("user-%02d", i)
		login, err := services[0].Login(username, "shared-user-password")
		if err != nil {
			t.Fatal(err)
		}
		claims, err := services[1].VerifyToken(login.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		if err := services[2].Authorize(claims, ConfigResource("prod", "APP", username), "w"); err != nil {
			t.Fatalf("concurrent role/permission missing for %s: %v", username, err)
		}
	}
	// Competing creations produce one committed credential, not per-node
	// password hashes for a username that appears to exist everywhere.
	results := make(chan error, len(services))
	for _, svc := range services {
		workers.Go(func() {
			_, err := svc.CreateUser("contended", "one-password")
			results <- err
		})
	}
	workers.Wait()
	close(results)
	success, conflict := 0, 0
	for err := range results {
		if err == nil {
			success++
		} else if errors.Is(err, ErrUserExists) {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || conflict != len(services)-1 {
		t.Fatalf("same-name creation success=%d conflict=%d", success, conflict)
	}
}

func TestFileStateAuthSurvivesReopenAndUsesLatestState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth-state.json")
	newBackend := func() store.StateStore {
		t.Helper()
		backend, err := store.NewFileStateStore(path, store.StateOptions{
			Name: "auth", EncryptionKey: []byte("0123456789abcdef0123456789abcdef"),
		})
		if err != nil {
			t.Fatal(err)
		}
		return backend
	}
	a := newStateAuth(t, newBackend(), true)
	old := seedStateReader(t, a)
	if err := a.UpdateUser("reader", "persisted-password"); err != nil {
		t.Fatal(err)
	}
	b := newStateAuth(t, newBackend(), false)
	if _, err := b.VerifyToken(old.AccessToken); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("file reopen revived token: %v", err)
	}
	login, err := b.Login("reader", "persisted-password")
	if err != nil {
		t.Fatal(err)
	}
	claims, err := a.VerifyToken(login.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.DeletePermission("reader-role", ConfigResource("prod", "APP", "app.env"), "r"); err != nil {
		t.Fatal(err)
	}
	if err := a.Authorize(claims, ConfigResource("prod", "APP", "app.env"), "r"); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("separate file store instance used cached grants: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("reader")) || bytes.Contains(raw, []byte("bcrypt")) {
		t.Fatal("encrypted independent Auth file exposes credential state")
	}
}
