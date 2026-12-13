package auth

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestConfigResourceMatchingAndBoundaries(t *testing.T) {
	for _, tc := range []struct {
		pattern, resource string
		allowed           bool
	}{
		{"public:APP:config/app.env", ConfigResource("", "APP", "app.env"), true},
		{"prod:APP:config/*", ConfigResource("prod", "APP", "nested/app.env"), true},
		{"prod:*:config/*", ConfigResource("prod", "OTHER", "app.env"), true},
		{"prod:APP:config/*", ConfigResource("dev", "APP", "app.env"), false},
		{"prod:APP:config/*", ConfigResource("prod", "OTHER", "app.env"), false},
		{"prod:APP:config/app*", ConfigResource("prod", "APP", "app.env"), false},
		{"*:APP:config/*", "prod:APP:naming/service", false},
		{"console/*", "console/users", false},
	} {
		if got := resourceMatches(tc.pattern, tc.resource); got != tc.allowed {
			t.Errorf("resourceMatches(%q, %q)=%v, want %v", tc.pattern, tc.resource, got, tc.allowed)
		}
	}
	if ConfigResource("a:b", "c", "d") == ConfigResource("a", "b:c", "d") {
		t.Fatal("namespace/group separators collide")
	}
	if ConfigResource("public", "APP", "*") == "public:APP:config/*" {
		t.Fatal("literal data ID wildcard must be escaped")
	}
}

func TestTokenAndAuthorizationUseCurrentMembership(t *testing.T) {
	s := NewService()
	if _, err := s.CreateUser("reader", "reader-password"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRole("read-config", "reader"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreatePermission("read-config", "prod:APP:config/*", "r"); err != nil {
		t.Fatal(err)
	}
	login, err := s.Login("reader", "reader-password")
	if err != nil {
		t.Fatal(err)
	}
	claims, err := s.VerifyToken(login.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	resource := ConfigResource("prod", "APP", "app.env")
	if err := s.Authorize(claims, resource, "r"); err != nil {
		t.Fatal(err)
	}
	if err := s.Authorize(claims, resource, "w"); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("write: %v", err)
	}
	if err := s.DeleteRole("read-config", "reader"); err != nil {
		t.Fatal(err)
	}
	if err := s.Authorize(claims, resource, "r"); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("stale claims: %v", err)
	}
	current, err := s.VerifyToken(login.AccessToken)
	if err != nil || current.Roles["read-config"] {
		t.Fatalf("current roles=%v err=%v", current.Roles, err)
	}
	if err := s.CreateRole(AdminRole, "reader"); err != nil {
		t.Fatal(err)
	}
	current, err = s.VerifyToken(login.AccessToken)
	if err != nil || !current.GlobalAdmin {
		t.Fatalf("assigned admin err=%v", err)
	}
	if err := s.DeleteRole(AdminRole, "reader"); err != nil {
		t.Fatal(err)
	}
	current, err = s.VerifyToken(login.AccessToken)
	if err != nil || current.GlobalAdmin {
		t.Fatalf("removed admin err=%v", err)
	}
	s.mu.Lock()
	s.users["reader"].Enabled = false
	s.mu.Unlock()
	if _, err := s.VerifyToken(login.AccessToken); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("disabled user: %v", err)
	}
	if err := s.Authorize(claims, resource, "r"); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("disabled stale claims: %v", err)
	}
}

func restoreAuthTestSnapshot(t *testing.T, source, target *Service) {
	t.Helper()
	snapshot, err := source.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if err := target.Restore(decoded); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialRevocationSurvivesSnapshotRestore(t *testing.T) {
	for _, change := range []string{"password", "recreate"} {
		t.Run(change, func(t *testing.T) {
			const secret = "same-secret-before-and-after-restart"
			s := NewServiceWithSecret(secret)
			if _, err := s.CreateUser("alice", "old-password"); err != nil {
				t.Fatal(err)
			}
			old, err := s.Login("alice", "old-password")
			if err != nil {
				t.Fatal(err)
			}
			password := "new-password"
			if change == "password" {
				if err := s.UpdateUser("alice", password); err != nil {
					t.Fatal(err)
				}
			} else {
				password = "old-password"
				if err := s.DeleteUser("alice"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.CreateUser("alice", password); err != nil {
					t.Fatal(err)
				}
			}
			restored := NewServiceWithSecret(secret)
			restoreAuthTestSnapshot(t, s, restored)
			if _, err := restored.VerifyToken(old.AccessToken); !errors.Is(err, ErrExpiredToken) {
				t.Fatalf("old token after restore: %v", err)
			}
			current, err := restored.Login("alice", password)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := restored.VerifyToken(current.AccessToken); err != nil {
				t.Fatalf("new token: %v", err)
			}
		})
	}
}

func TestLegacyTokenRequiresLogin(t *testing.T) {
	s := NewService()
	if _, err := s.CreateUser("alice", "alice-password"); err != nil {
		t.Fatal(err)
	}
	legacy, err := s.tokens.issue("alice", false, nil, DefaultTokenTTL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifyToken(legacy); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("legacy token accepted: %v", err)
	}
}

func TestSharedCredentialTokenIgnoresLocalGeneration(t *testing.T) {
	const secret = "shared-signing-secret"
	a := NewServiceWithSecret(secret)
	if _, err := a.CreateUser("alice", "old-password"); err != nil {
		t.Fatal(err)
	}
	if err := a.UpdateUser("alice", "new-password"); err != nil {
		t.Fatal(err)
	}
	b := NewServiceWithSecret(secret)
	restoreAuthTestSnapshot(t, a, b)
	login, err := b.Login("alice", "new-password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.VerifyToken(login.AccessToken); err != nil {
		t.Fatalf("current token from restored peer rejected: %v", err)
	}
	if err := a.UpdateUser("alice", "third-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.VerifyToken(login.AccessToken); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("old peer token after next change: %v", err)
	}
}
