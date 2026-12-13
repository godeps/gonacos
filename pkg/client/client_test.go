package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeClientResult(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data})
}

func queryResult(content string) map[string]any {
	return map[string]any{
		"resultCode": 200, "errorCode": 0, "success": true,
		"content": content, "contentType": "dotenv", "md5": "digest",
		"lastModified": 12345, "beta": true,
	}
}

func TestClientConfigurationLifecycle(t *testing.T) {
	const token = "test-access-token"
	const content = "MODEL_API_KEY='secret & + = value'\n"
	var mu sync.Mutex
	var stored string
	var deleted bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("access token was not supplied in the header")
		}
		if strings.Contains(r.URL.RawQuery, token) {
			t.Error("access token leaked into request URL")
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.Method == http.MethodDelete {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			body, err := url.ParseQuery(string(raw))
			if err != nil {
				t.Error(err)
			}
			for key, values := range body {
				r.Form[key] = values
			}
		}
		if r.Form.Get("namespaceId") != "public" || r.Form.Get("groupName") != "DEFAULT_GROUP" || r.Form.Get("dataId") != "service.env" {
			t.Error("configuration identity was not preserved")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /nacos/v3/console/cs/config":
			stored = r.Form.Get("content")
			if r.Form.Get("type") != "dotenv" {
				t.Error("configuration type was not sent")
			}
			writeClientResult(w, true)
		case "GET /nacos/v3/client/cs/config":
			writeClientResult(w, queryResult(stored))
		case "DELETE /nacos/v3/console/cs/config":
			deleted = true
			writeClientResult(w, true)
		default:
			t.Error("unexpected route")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	c, err := New(Options{ServerURL: server.URL + "/nacos/", Token: token})
	if err != nil {
		t.Fatal(err)
	}
	key := ConfigKey{DataID: "service.env"}
	if err := c.Publish(context.Background(), Config{Key: key, Content: content, Type: "dotenv"}); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != content || got.Type != "dotenv" || got.MD5 != "digest" || got.LastModified != 12345 || !got.Beta {
		t.Fatal("configuration content or metadata did not round-trip")
	}
	if got.Key.NamespaceID != DefaultNamespace || got.Key.GroupName != DefaultGroup {
		t.Fatal("result must report the normalized identity")
	}
	if err := c.Delete(context.Background(), key); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !deleted {
		t.Fatal("delete request was not received")
	}
}

func TestClientConcurrentLoginAndRefresh(t *testing.T) {
	var logins atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v3/auth/user/login" {
			_ = r.ParseForm()
			if r.PostForm.Get("username") != "worker" || r.PostForm.Get("password") != "opaque password" {
				t.Error("login credentials were not form encoded")
			}
			if r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" {
				t.Error("login should not send credentials in query parameters or an existing token")
			}
			logins.Add(1)
			writeClientResult(w, map[string]any{"accessToken": "issued-token", "tokenTtl": 3600})
			return
		}
		if r.Header.Get("Authorization") != "Bearer issued-token" {
			t.Error("issued access token is missing")
		}
		writeClientResult(w, queryResult("VALUE=1"))
	}))
	defer server.Close()
	c, err := New(Options{ServerURL: server.URL, Username: "worker", Password: "opaque password"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Get(context.Background(), ConfigKey{DataID: "runtime"}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if logins.Load() != 1 {
		t.Fatalf("concurrent callers should share one login, got %d", logins.Load())
	}
	c.tokenMu.Lock()
	c.refreshAt = time.Now().Add(-time.Second)
	c.tokenMu.Unlock()
	if _, err := c.Get(context.Background(), ConfigKey{DataID: "runtime"}); err != nil {
		t.Fatal(err)
	}
	if logins.Load() != 2 {
		t.Fatal("expired cached token was not refreshed")
	}
}

func TestClientPreservesEscapedBasePathAndQueryValues(t *testing.T) {
	key := ConfigKey{NamespaceID: "namespace + one", GroupName: "group&two", DataID: "service +&?.env"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/tenant%2Fname/prefix%20path/v3/client/cs/config" {
			t.Error("encoded server mount prefix was changed")
		}
		query := r.URL.Query()
		if query.Get("namespaceId") != key.NamespaceID || query.Get("groupName") != key.GroupName || query.Get("dataId") != key.DataID {
			t.Error("configuration identifiers did not survive URL encoding")
		}
		writeClientResult(w, queryResult("VALUE=literal"))
	}))
	defer server.Close()
	c, err := New(Options{ServerURL: server.URL + "/tenant%2Fname/prefix%20path/"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(context.Background(), key); err != nil {
		t.Fatal(err)
	}
}

func TestClientReportsErrorsWithoutResponseContents(t *testing.T) {
	const sensitive = "secret-value-must-never-appear"
	cases := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"not found inside HTTP 200", 200, `{"code":404,"message":"` + sensitive + `","data":null}`, ErrNotFound},
		{"not found inside query result", 200, `{"code":0,"data":{"resultCode":500,"errorCode":404,"content":"` + sensitive + `"}}`, ErrNotFound},
		{"authentication failure", 401, `{"code":403,"message":"` + sensitive + `"}`, ErrUnauthorized},
		{"permission failure", 403, `{"code":403,"message":"` + sensitive + `"}`, ErrForbidden},
		{"invalid body", 200, sensitive, nil},
		{"non JSON error", 500, sensitive, nil},
		{"missing result code", 200, `{"data":{"content":"` + sensitive + `"}}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			c, err := New(Options{ServerURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Get(context.Background(), ConfigKey{DataID: "runtime"})
			if err == nil || strings.Contains(err.Error(), sensitive) {
				t.Fatal("expected a sanitized error")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("unexpected error category: %v", err)
			}
		})
	}
}

func TestClientRejectsCrossOriginRedirectBeforeCredentialsAreSent(t *testing.T) {
	var destinationCalls atomic.Int64
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destinationCalls.Add(1)
		writeClientResult(w, queryResult("TOKEN=leaked"))
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	c, err := New(Options{
		ServerURL: source.URL, Token: "private-token",
		HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(context.Background(), ConfigKey{DataID: "runtime"}); err == nil {
		t.Fatal("expected cross-origin redirect to fail")
	}
	if destinationCalls.Load() != 0 {
		t.Fatal("credentials were allowed to reach a redirect destination")
	}
}

func TestClientCancellationAndResponseBound(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer server.Close()
		c, _ := New(Options{ServerURL: server.URL})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err := c.Get(ctx, ConfigKey{DataID: "runtime"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline was not preserved: %v", err)
		}
	})
	t.Run("response bound", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("x", 256)))
		}))
		defer server.Close()
		c, _ := New(Options{ServerURL: server.URL, MaxResponseBytes: 128})
		if _, err := c.Get(context.Background(), ConfigKey{DataID: "runtime"}); err == nil || !strings.Contains(err.Error(), "size limit") {
			t.Fatalf("response size limit was not enforced: %v", err)
		}
	})
}

func TestNewValidatesOptionsAndDoesNotMutateHTTPClient(t *testing.T) {
	for _, endpoint := range []string{
		"", "file:///tmp/config", "https://user:private-password@example.com",
		"https://example.com?token=private-token", "https://example.com#fragment",
	} {
		if _, err := New(Options{ServerURL: endpoint}); err == nil {
			t.Error("expected invalid server URL to be rejected")
		} else if strings.Contains(err.Error(), "private-") {
			t.Error("URL credentials leaked through validation error")
		}
	}
	for _, options := range []Options{
		{ServerURL: "https://example.com", Token: "token", Username: "worker", Password: "password"},
		{ServerURL: "https://example.com", Username: "worker"},
		{ServerURL: "https://example.com", Token: "token\r\nheader: injected"},
		{ServerURL: "https://example.com", Timeout: -time.Second},
		{ServerURL: "https://example.com", MaxResponseBytes: math.MaxInt64},
	} {
		if _, err := New(options); err == nil {
			t.Error("expected invalid options to fail")
		}
	}
	hc := &http.Client{}
	c, err := New(Options{ServerURL: "https://example.com", HTTPClient: hc})
	if err != nil {
		t.Fatal(err)
	}
	if hc.Timeout != 0 || hc.CheckRedirect != nil || c.http.Timeout != DefaultTimeout {
		t.Fatal("caller-owned HTTP client was changed or default timeout is missing")
	}
}
