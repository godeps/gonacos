package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/godeps/gonacos/pkg/auth"
	"github.com/godeps/gonacos/pkg/config"
	grpcsrv "github.com/godeps/gonacos/pkg/protocol/grpc"
)

const (
	durableTestAuthKey     = "gonacos:state:auth"
	durableTestConfigKey   = "gonacos:state:config"
	durableTestManifestKey = "gonacos:state:manifest"
	durableTestContent     = "DATABASE_PASSWORD=durable-config-test-secret"
	durableTestDiagnostic  = "durable-backend-private-diagnostic"
)

type durableRPCResult struct {
	ResultCode int    `json:"resultCode"`
	ErrorCode  int    `json:"errorCode"`
	Success    bool   `json:"success"`
	Message    string `json:"message"`
	Content    string `json:"content"`
}

func durableHTTPRequest(s *Server, method, path, token string, form url.Values) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form == nil {
		body = strings.NewReader("")
	} else {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	req.RemoteAddr = "127.0.0.1:23456"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	s.httpSrv.Handler.ServeHTTP(w, req)
	return w
}

func durableGRPCQuery(t *testing.T, s *Server, token string) (durableRPCResult, []byte) {
	t.Helper()
	payload := grpcsrv.Payload{
		Metadata: grpcsrv.Metadata{Type: "ConfigQueryRequest", Headers: map[string]string{"accessToken": token}},
		Body:     grpcsrv.Any{Value: []byte(`{"tenant":"public","group":"APP","dataId":"app.env","requestId":"durable-query"}`)},
	}
	var request bytes.Buffer
	if err := grpcsrv.WriteFrame(&request, grpcsrv.Frame{Payload: payload.Encode()}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/Request/request", &request)
	req.Header.Set("Content-Type", "application/grpc")
	req.RemoteAddr = "127.0.0.1:23456"
	w := httptest.NewRecorder()
	s.grpcSrv.ServeHTTP(w, req)
	if status := w.Result().Header.Get("grpc-status"); status != "0" {
		t.Fatalf("business response used gRPC transport status %q", status)
	}
	frame, err := grpcsrv.ReadFrame(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	response, err := grpcsrv.DecodePayload(frame.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if response.Metadata.Type != "ConfigQueryResponse" {
		t.Fatalf("unexpected RPC response type %q", response.Metadata.Type)
	}
	var result durableRPCResult
	if err := json.Unmarshal(response.Body.Value, &result); err != nil {
		t.Fatal(err)
	}
	return result, response.Body.Value
}

func assertDurableHTTPUnavailable(t *testing.T, response *httptest.ResponseRecorder, forbidden ...string) {
	t.Helper()
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("HTTP status = %d, want 503; body = %s", response.Code, response.Body.String())
	}
	var result struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.Code != 503 {
		t.Fatalf("unavailable response is not a 503 JSON error: %s", response.Body.String())
	}
	assertDurableNoDiagnostics(t, response.Body.Bytes(), forbidden...)
}

func assertDurableNoDiagnostics(t *testing.T, body []byte, forbidden ...string) {
	t.Helper()
	forbidden = append(forbidden, durableTestContent, durableTestDiagnostic,
		durableTestAuthKey, durableTestConfigKey, "connection refused", "dial tcp", "WRONGTYPE")
	for _, value := range forbidden {
		if value != "" && bytes.Contains(body, []byte(value)) {
			t.Fatalf("failure response leaked private state or backend diagnostics: %s", body)
		}
	}
}

func TestDurableStateFailureResponses(t *testing.T) {
	// One server exercises both protocols without serving sockets or creating an
	// SDK background client. The Redis instance and durable keys belong to this
	// test only.
	mr := miniredis.RunT(t)
	redisAddr := mr.Addr()
	opts := []Option{
		WithAddr("127.0.0.1:0"), WithGRPCAddr("127.0.0.1:0"),
		WithRedisAddr(redisAddr), WithDataDir(t.TempDir()), WithRoot("../.."),
		WithAuthRequired(true), WithAuthSecret("durable-server-test-signing-secret"),
		WithAdminPassword("durable-admin-password"), WithStrictSnapshot(true),
		WithSnapshotInterval(time.Hour), WithStateRefreshInterval(-time.Second),
		WithRedisDialTimeout(250 * time.Millisecond), WithRedisReadTimeout(time.Second),
		WithRedisWriteTimeout(time.Second), WithRedisPoolTimeout(time.Second),
		WithLoginThrottle(1, time.Hour, time.Hour), WithHTTPRateLimit(-1, 1),
		WithLogger(stubCustomLogger{}),
	}
	s, err := New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})
	if _, err := s.bundle.Auth.CreateUser("scoped-reader", "durable-reader-password"); err != nil {
		t.Fatal(err)
	}
	if err := s.bundle.Auth.CreateRole("app-reader", "scoped-reader"); err != nil {
		t.Fatal(err)
	}
	if err := s.bundle.Auth.CreatePermission("app-reader", auth.ConfigResource("public", "APP", "app.env"), "r"); err != nil {
		t.Fatal(err)
	}
	reader, err := s.bundle.Auth.Login("scoped-reader", "durable-reader-password")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := s.bundle.Auth.Login("nacos", "durable-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.bundle.Config.Publish(config.PublishRequest{
		NamespaceID: "public", GroupName: "APP", DataID: "app.env", Content: durableTestContent,
	}); err != nil {
		t.Fatal(err)
	}
	authRecord, err := mr.Get(durableTestAuthKey)
	if err != nil {
		t.Fatal(err)
	}
	configRecord, err := mr.Get(durableTestConfigKey)
	if err != nil {
		t.Fatal(err)
	}
	manifestRecord, err := mr.Get(durableTestManifestKey)
	if err != nil {
		t.Fatal(err)
	}

	const configPath = "/v3/client/cs/config?namespaceId=public&groupName=APP&dataId=app.env"
	assertHealthy := func(t *testing.T) {
		t.Helper()
		httpResult := durableHTTPRequest(s, http.MethodGet, configPath, reader.AccessToken, nil)
		if httpResult.Code != http.StatusOK || !strings.Contains(httpResult.Body.String(), durableTestContent) {
			t.Fatalf("scoped HTTP read did not recover: status=%d body=%s", httpResult.Code, httpResult.Body.String())
		}
		rpcResult, body := durableGRPCQuery(t, s, reader.AccessToken)
		if rpcResult.ResultCode != 200 || !rpcResult.Success || rpcResult.Content != durableTestContent {
			t.Fatalf("scoped RPC read did not recover: %s", body)
		}
	}
	assertUnavailable := func(t *testing.T) {
		t.Helper()
		response := durableHTTPRequest(s, http.MethodGet, configPath, reader.AccessToken, nil)
		assertDurableHTTPUnavailable(t, response, redisAddr, reader.AccessToken)
		rpcResult, body := durableGRPCQuery(t, s, reader.AccessToken)
		if rpcResult.ResultCode != 500 || rpcResult.ErrorCode != 503 || rpcResult.Success || rpcResult.Content != "" {
			t.Errorf("RPC storage failure must be a typed 503 business response: %s", body)
		}
		assertDurableNoDiagnostics(t, body, redisAddr, reader.AccessToken)
	}
	assertHealthy(t)

	faults := []struct {
		name  string
		start func()
		end   func() error
	}{
		{"redis_error", func() { mr.SetError("ERR " + durableTestDiagnostic) }, func() error { mr.SetError(""); return nil }},
		{"redis_closed", func() { mr.Close() }, mr.Restart},
		{"identity_missing", func() { mr.Del(durableTestAuthKey) }, func() error { return mr.Set(durableTestAuthKey, authRecord) }},
	}
	for _, fault := range faults {
		if !t.Run(fault.name, func(t *testing.T) {
			fault.start()
			defer func() {
				if err := fault.end(); err != nil {
					t.Errorf("restore test backend: %v", err)
				}
			}()
			assertUnavailable(t)
			// The threshold is one. Repeated storage failures, including the
			// official SDK alias, must stay 503 instead of locking this user.
			for _, loginPath := range []string{"/v3/auth/user/login", "/v1/auth/users/login", "/nacos/v1/auth/users/login"} {
				response := durableHTTPRequest(s, http.MethodPost, loginPath, "", url.Values{
					"username": {"scoped-reader"}, "password": {"durable-reader-password"},
				})
				assertDurableHTTPUnavailable(t, response, redisAddr)
			}
			if fault.name == "identity_missing" {
				if mr.Exists(durableTestAuthKey) {
					t.Fatal("request silently recreated missing identity state")
				}
				fresh, err := New(opts...)
				if err == nil {
					_ = fresh.Shutdown(context.Background())
					t.Fatal("restart silently initialized identity state despite an existing manifest")
				}
				if mr.Exists(durableTestAuthKey) {
					t.Fatal("failed restart recreated missing identity state")
				}
			}
		}) {
			return
		}
		// The same original token must work without login or service restart.
		assertHealthy(t)
		if got, err := mr.Get(durableTestAuthKey); err != nil || got != authRecord {
			t.Fatal("fault handling changed the authoritative identity record")
		}
		if got, err := mr.Get(durableTestManifestKey); err != nil || got != manifestRecord {
			t.Fatal("fault handling changed the initialization manifest")
		}
	}

	if !t.Run("config_corrupt", func(t *testing.T) {
		if err := mr.Set(durableTestConfigKey, durableTestDiagnostic); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := mr.Set(durableTestConfigKey, configRecord); err != nil {
				t.Errorf("restore exact config record: %v", err)
			}
		}()
		if _, err := s.bundle.Auth.VerifyToken(reader.AccessToken); err != nil {
			t.Fatalf("identity state should remain available: %v", err)
		}
		assertUnavailable(t)
		backup := durableHTTPRequest(s, http.MethodGet, "/v3/admin/ops/backup", admin.AccessToken, nil)
		assertDurableHTTPUnavailable(t, backup, redisAddr, reader.AccessToken, admin.AccessToken)
		if backup.Header().Get("Content-Disposition") != "" || strings.Contains(backup.Body.String(), "\"services\"") {
			t.Fatal("failed backup returned a partial downloadable snapshot")
		}
		if got, err := mr.Get(durableTestConfigKey); err != nil || got != durableTestDiagnostic {
			t.Fatal("read or backup replaced corrupt config state")
		}
	}) {
		return
	}
	assertHealthy(t)
	backup := durableHTTPRequest(s, http.MethodGet, "/v3/admin/ops/backup", admin.AccessToken, nil)
	if backup.Code != http.StatusOK || backup.Header().Get("Content-Disposition") == "" {
		t.Fatalf("backup did not recover after exact record restoration: status=%d", backup.Code)
	}

	// Storage outages did not contribute to login lockout. Confirm both login
	// routes still work, then verify genuine credential failures still count.
	for _, path := range []string{"/v3/auth/user/login", "/v1/auth/users/login"} {
		response := durableHTTPRequest(s, http.MethodPost, path, "", url.Values{
			"username": {"scoped-reader"}, "password": {"durable-reader-password"},
		})
		if response.Code != http.StatusOK {
			t.Fatalf("storage failures locked the account: status=%d", response.Code)
		}
	}
	badPassword := durableHTTPRequest(s, http.MethodPost, "/v3/auth/user/login", "", url.Values{
		"username": {"scoped-reader"}, "password": {"incorrect-password"},
	})
	if badPassword.Code != http.StatusUnauthorized {
		t.Fatalf("bad credentials status = %d, want 401", badPassword.Code)
	}
	locked := durableHTTPRequest(s, http.MethodPost, "/v1/auth/users/login", "", url.Values{
		"username": {"scoped-reader"}, "password": {"durable-reader-password"},
	})
	if locked.Code != http.StatusTooManyRequests {
		t.Fatalf("real credential failures did not activate the shared login throttle: %d", locked.Code)
	}
}
