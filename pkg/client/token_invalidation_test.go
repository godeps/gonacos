package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func writeRejectedToken(w http.ResponseWriter) {
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": 403, "message": "invalid token"})
}

func TestClientReauthenticatesAfterServerRestartWithoutReplayingRequests(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			var generation, logins, requests, writes atomic.Int64
			generation.Store(1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				token := fmt.Sprintf("generation-%d", generation.Load())
				if r.URL.Path == "/v3/auth/user/login" {
					logins.Add(1)
					writeClientResult(w, map[string]any{"accessToken": token, "tokenTtl": 3600})
					return
				}
				requests.Add(1)
				if r.Header.Get("Authorization") != "Bearer "+token {
					writeRejectedToken(w)
					return
				}
				if r.Method == http.MethodPost {
					writes.Add(1)
					writeClientResult(w, true)
					return
				}
				writeClientResult(w, queryResult("VALUE=1"))
			}))
			defer server.Close()
			c, err := New(Options{ServerURL: server.URL, Username: "worker", Password: "test-password"})
			if err != nil {
				t.Fatal(err)
			}
			key := ConfigKey{DataID: "runtime"}
			if _, err := c.Get(context.Background(), key); err != nil {
				t.Fatal(err)
			}
			generation.Store(2) // A restart invalidates the previously issued token.
			call := func() error {
				if method == http.MethodPost {
					return c.Publish(context.Background(), Config{Key: key, Content: "VALUE=2"})
				}
				_, err := c.Get(context.Background(), key)
				return err
			}
			if err := call(); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("the failed request must still report authentication failure: %v", err)
			}
			if logins.Load() != 1 || requests.Load() != 2 || writes.Load() != 0 {
				t.Fatal("an authentication failure must not log in again or replay the failed request")
			}
			if err := call(); err != nil {
				t.Fatalf("the next explicit call should log in with the server again: %v", err)
			}
			if logins.Load() != 2 || requests.Load() != 3 {
				t.Fatal("the next explicit call did not obtain and use one replacement token")
			}
			if method == http.MethodPost && writes.Load() != 1 {
				t.Fatal("publish should be applied exactly once after the caller tries again")
			}
		})
	}
}

func TestLateUnauthorizedResponseDoesNotClearNewerLoginToken(t *testing.T) {
	var generation, logins atomic.Int64
	generation.Store(1)
	slowStarted, releaseSlow := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v3/auth/user/login" {
			logins.Add(1)
			writeClientResult(w, map[string]any{
				"accessToken": fmt.Sprintf("generation-%d", generation.Load()), "tokenTtl": 3600,
			})
			return
		}
		if r.URL.Query().Get("dataId") == "slow" {
			close(slowStarted)
			<-releaseSlow
			writeRejectedToken(w)
			return
		}
		if r.Header.Get("Authorization") != fmt.Sprintf("Bearer generation-%d", generation.Load()) {
			writeRejectedToken(w)
			return
		}
		writeClientResult(w, queryResult("VALUE=1"))
	}))
	defer server.Close()
	defer func() {
		select {
		case <-releaseSlow:
		default:
			close(releaseSlow)
		}
	}()
	c, err := New(Options{ServerURL: server.URL, Username: "worker", Password: "test-password"})
	if err != nil {
		t.Fatal(err)
	}
	key := ConfigKey{DataID: "runtime"}
	if _, err := c.Get(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	slowDone := make(chan error, 1)
	go func() {
		_, err := c.Get(context.Background(), ConfigKey{DataID: "slow"})
		slowDone <- err
	}()
	<-slowStarted
	generation.Store(2)
	if _, err := c.Get(context.Background(), key); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("the old token should be rejected")
	}
	if _, err := c.Get(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	close(releaseSlow)
	if err := <-slowDone; !errors.Is(err, ErrUnauthorized) {
		t.Fatal("the delayed request should still fail")
	}
	if _, err := c.Get(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	if logins.Load() != 2 {
		t.Fatal("a delayed failure cleared the replacement token")
	}
}

func TestClientRetainsStaticTokensAndForbiddenLoginTokens(t *testing.T) {
	for _, tc := range []struct {
		name, token string
		status      int
		want        error
		wantLogins  int64
	}{
		{"static token", "fixed-token", http.StatusUnauthorized, ErrUnauthorized, 0},
		{"permission denied", "", http.StatusForbidden, ErrForbidden, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logins atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v3/auth/user/login" {
					logins.Add(1)
					writeClientResult(w, map[string]any{"accessToken": "login-token", "tokenTtl": 3600})
					return
				}
				wantToken := tc.token
				if wantToken == "" {
					wantToken = "login-token"
				}
				if r.Header.Get("Authorization") != "Bearer "+wantToken {
					t.Error("an authentication token was unexpectedly discarded")
				}
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": tc.status})
			}))
			defer server.Close()
			opts := Options{ServerURL: server.URL, Token: tc.token}
			if opts.Token == "" {
				opts.Username, opts.Password = "worker", "test-password"
			}
			c, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if _, err := c.Get(context.Background(), ConfigKey{DataID: "runtime"}); !errors.Is(err, tc.want) {
					t.Fatalf("unexpected error category: %v", err)
				}
			}
			if logins.Load() != tc.wantLogins {
				t.Fatal("static tokens and forbidden login tokens must not trigger reauthentication")
			}
		})
	}
}
