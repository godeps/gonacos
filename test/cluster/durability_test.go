package cluster

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	gonacos "github.com/godeps/gonacos/pkg/client"
)

func TestAcknowledgedStateSurvivesImmediateKill(t *testing.T) {
	f := newIsolatedFixture(t, "")
	n, process := f.start(true)
	const existingID = "crash-existing"
	const publishedID = "crash-published"
	const oldContent = "old-synthetic-configuration"
	const newContent = "acknowledged-synthetic-configuration"
	const readerName = "crash-reader"
	const readerPass = "crash-reader-original-password"
	const changedPass = "crash-reader-changed-password"
	const readerRole = "crash-reader-role"
	readerValues := url.Values{"username": {readerName}, "role": {readerRole}}
	if err := publishConfig(n, existingID, oldContent); err != nil {
		t.Fatal(err)
	}
	mustNodeAPI(t, n, http.MethodPost, "/v3/auth/user", url.Values{
		"username": {readerName}, "password": {readerPass},
	})
	mustNodeAPI(t, n, http.MethodPost, "/v3/auth/role", readerValues)
	mustNodeAPI(t, n, http.MethodPost, "/v3/auth/permission", url.Values{
		"role": {readerRole}, "resource": {"public:DEFAULT_GROUP:config/" + publishedID}, "action": {"r"},
	})
	readerToken, err := loginAs(n.apiAddr, readerName, readerPass)
	if err != nil {
		t.Fatal(err)
	}
	// Create a valid but deliberately old periodic snapshot once. Every
	// following shutdown is SIGKILL, so no final snapshot can hide data loss.
	process.stopGracefully(t)
	legacyPath := filepath.Join(f.dataDir, "snapshot.json")
	legacy, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(legacy, []byte(oldContent)) ||
		!bytes.Contains(legacy, []byte("gonacos/encrypted-snapshot/v1")) {
		t.Fatal("legacy snapshot was not encrypted")
	}
	legacyDigest := sha256.Sum256(legacy)
	requireOldSnapshot := func() {
		t.Helper()
		data, err := os.ReadFile(legacyPath)
		if err != nil || sha256.Sum256(data) != legacyDigest {
			t.Fatalf("crash path unexpectedly replaced old snapshot: %v", err)
		}
	}
	requirePrivateState := func() {
		t.Helper()
		for _, name := range []string{"auth", "config", "manifest"} {
			data, err := os.ReadFile(filepath.Join(f.dataDir, "state", name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			var record struct {
				Version  string
				Encoding string
				HMAC     string
			}
			if err := json.Unmarshal(data, &record); err != nil ||
				record.Version != "gonacos/state/v1" || record.Encoding != "AES-256-GCM" || record.HMAC == "" {
				t.Fatalf("%s state is not encrypted and authenticated: %v", name, err)
			}
			for _, value := range []string{oldContent, newContent, readerPass, changedPass} {
				if bytes.Contains(data, []byte(value)) {
					t.Fatalf("%s record contains plaintext test data", name)
				}
			}
		}
	}

	n, process = f.start(false)
	if err := publishConfig(n, publishedID, newContent); err != nil {
		t.Fatal(err)
	}
	process.killNow(t)
	requireOldSnapshot()
	requirePrivateState()

	n, process = f.start(false)
	mustReadConfig(t, n, publishedID, newContent)
	if err := publishConfig(n, existingID, newContent); err != nil {
		t.Fatal(err)
	}
	process.killNow(t)
	requireOldSnapshot()

	n, process = f.start(false)
	mustReadConfig(t, n, existingID, newContent)
	if err := deleteConfig(n, existingID); err != nil {
		t.Fatal(err)
	}
	process.killNow(t)
	requireOldSnapshot()

	n, process = f.start(false)
	if got, err := getConfig(n, existingID); !errors.Is(err, gonacos.ErrNotFound) {
		t.Fatalf("deleted config resurrected after crash: content=%q error=%v", got, err)
	}
	reader := &node{apiAddr: n.apiAddr, token: readerToken}
	mustReadConfig(t, reader, publishedID, newContent)
	mustNodeAPI(t, n, http.MethodDelete, "/v3/auth/role", readerValues)
	process.killNow(t)
	requireOldSnapshot()

	n, process = f.start(false)
	reader.apiAddr = n.apiAddr
	if _, err := getConfig(reader, publishedID); !errors.Is(err, gonacos.ErrForbidden) {
		t.Fatalf("role removal was not durable: %v", err)
	}
	mustNodeAPI(t, n, http.MethodPost, "/v3/auth/role", readerValues)
	mustReadConfig(t, reader, publishedID, newContent)
	mustNodeAPI(t, n, http.MethodPut, "/v3/auth/user", url.Values{
		"username": {readerName}, "newPassword": {changedPass},
	})
	process.killNow(t)
	requireOldSnapshot()

	n, process = f.start(false)
	reader.apiAddr = n.apiAddr
	if _, err := getConfig(reader, publishedID); !errors.Is(err, gonacos.ErrUnauthorized) {
		t.Fatalf("old token survived acknowledged password change and crash: %v", err)
	}
	newToken, err := loginAs(n.apiAddr, readerName, changedPass)
	if err != nil {
		t.Fatalf("changed credential was not durable: %v", err)
	}
	mustReadConfig(t, &node{apiAddr: n.apiAddr, token: newToken}, publishedID, newContent)
	if _, err := loginAs(n.apiAddr, readerName, readerPass); !errors.Is(err, gonacos.ErrUnauthorized) {
		t.Fatalf("old password was restored from legacy snapshot: %v", err)
	}
	process.killNow(t)
	requireOldSnapshot()
	requirePrivateState()

	// A manifest confirms initialization. Deleting a required record must
	// reject startup, even with a valid older whole-service snapshot nearby.
	for _, name := range []string{"auth", "config"} {
		path := filepath.Join(f.dataDir, "state", name+".json")
		committed, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		f.requireStartupFailure()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("missing %s state was recreated from an old snapshot", name)
		}
		if err := os.WriteFile(path, committed, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIdentityChangesAreImmediateAcrossNodes(t *testing.T) {
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	username, role, dataID := "cluster-reader-"+suffix, "cluster-role-"+suffix, "cluster-auth-"+suffix
	password, newPassword := "cluster-reader-original-password", "cluster-reader-new-password"
	content := "cross-node-synthetic-secret"
	admin := nodes[0]
	if err := publishConfig(admin, dataID, content); err != nil {
		t.Fatal(err)
	}
	mustNodeAPI(t, admin, http.MethodPost, "/v3/auth/user", url.Values{
		"username": {username}, "password": {password},
	})
	roleValues := url.Values{"role": {role}, "username": {username}}
	permissionValues := url.Values{"role": {role}, "resource": {"public:DEFAULT_GROUP:config/" + dataID}, "action": {"r"}}
	mustNodeAPI(t, admin, http.MethodPost, "/v3/auth/role", roleValues)
	mustNodeAPI(t, admin, http.MethodPost, "/v3/auth/permission", permissionValues)
	token, err := loginAs(admin.apiAddr, username, password)
	if err != nil {
		t.Fatal(err)
	}
	readers := []*node{
		{apiAddr: nodes[1].apiAddr, token: token},
		{apiAddr: nodes[2].apiAddr, token: token},
	}
	assertAllowed := func() {
		t.Helper()
		for _, reader := range readers {
			mustReadConfig(t, reader, dataID, content)
		}
	}
	assertDenied := func(want error) {
		t.Helper()
		for i, reader := range readers {
			// No polling or grace interval: the first request after the ACK
			// must use the newly committed identity and permission state.
			if _, err := getConfig(reader, dataID); !errors.Is(err, want) {
				t.Fatalf("node %d first access after identity change: %v; want %v", i+1, err, want)
			}
		}
	}
	assertAllowed()
	mustNodeAPI(t, admin, http.MethodDelete, "/v3/auth/role", roleValues)
	assertDenied(gonacos.ErrForbidden)
	mustNodeAPI(t, admin, http.MethodPost, "/v3/auth/role", roleValues)
	assertAllowed()
	mustNodeAPI(t, admin, http.MethodDelete, "/v3/auth/permission", permissionValues)
	assertDenied(gonacos.ErrForbidden)
	mustNodeAPI(t, admin, http.MethodPost, "/v3/auth/permission", permissionValues)
	assertAllowed()
	mustNodeAPI(t, admin, http.MethodPut, "/v3/auth/user", url.Values{
		"username": {username}, "newPassword": {newPassword},
	})
	assertDenied(gonacos.ErrUnauthorized)
	freshToken, err := loginAs(nodes[1].apiAddr, username, newPassword)
	if err != nil {
		t.Fatal(err)
	}
	mustReadConfig(t, &node{apiAddr: nodes[2].apiAddr, token: freshToken}, dataID, content)
	// New login and a restored permission do not revive an old credential.
	assertDenied(gonacos.ErrUnauthorized)
	mustNodeAPI(t, admin, http.MethodDelete, "/v3/auth/user", url.Values{"username": {username}})
	if _, err := getConfig(&node{apiAddr: nodes[2].apiAddr, token: freshToken}, dataID); !errors.Is(err, gonacos.ErrUnauthorized) {
		t.Fatalf("deleted user token remained valid on another node: %v", err)
	}
}

func TestRedisOutageReturnsUnavailableAndRecovers(t *testing.T) {
	redisServer, err := miniredis.Run()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(redisServer.Close)
	f := newIsolatedFixture(t, redisServer.Addr())
	n, process := f.start(true)
	dataID := "redis-outage-config"
	if err := publishConfig(n, dataID, "before-outage"); err != nil {
		t.Fatal(err)
	}
	redisServer.Close()
	requireUnavailable := func(name string, err error) {
		t.Helper()
		var apiErr *gonacos.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s during Redis outage: %v; want HTTP 503", name, err)
		}
	}
	_, readErr := getConfig(n, dataID)
	requireUnavailable("read", readErr)
	requireUnavailable("publish", publishConfig(n, dataID, "uncommitted"))
	requireUnavailable("delete", deleteConfig(n, dataID))
	if err := redisServer.Restart(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err = getConfig(n, dataID)
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("Redis reconnect: %v", err)
	}
	mustReadConfig(t, n, dataID, "before-outage")
	if err := publishConfig(n, dataID, "after-reconnect"); err != nil {
		t.Fatal(err)
	}
	mustReadConfig(t, n, dataID, "after-reconnect")
	process.stopGracefully(t)
}
