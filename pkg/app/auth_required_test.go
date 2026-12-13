package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	authsvc "github.com/godeps/gonacos/pkg/auth"
	configsvc "github.com/godeps/gonacos/pkg/config"
)

func TestRequiredHTTPConfigAuthorizationAndAudit(t *testing.T) {
	svc, adminToken, readerToken := newAuthTestServices(t)
	if err := svc.CreateRole("reader", "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreatePermission("reader", "public:APP:config/*", "r"); err != nil {
		t.Fatal(err)
	}
	bundle := NewServiceBundle()
	bundle.Auth, bundle.AuthRequired = svc, true
	audit := &recordingAuditLogger{}
	bundle.AuditLogger = audit
	if err := bundle.Config.Publish(configsvc.PublishRequest{NamespaceID: "public", GroupName: "APP", DataID: "app.env", Content: "VALUE=1"}); err != nil {
		t.Fatal(err)
	}
	handler := NewHandlerWithServices("../..", bundle)
	for _, tc := range []struct {
		name, method, path, body, token string
		status                          int
	}{
		{"anonymous console", "GET", "/v3/console/cs/config?groupName=APP&dataId=app.env", "", "", 401},
		{"anonymous client", "GET", "/v3/client/cs/config?groupName=APP&dataId=app.env", "", "", 401},
		{"invalid token", "GET", "/v3/client/cs/config?groupName=APP&dataId=app.env", "", "invalid-sensitive-token", 401},
		{"reader console", "GET", "/v3/console/cs/config?groupName=APP&dataId=app.env", "", readerToken, 200},
		{"reader client", "GET", "/nacos/v3/client/cs/config?namespaceId=public&groupName=APP&dataId=app.env", "", readerToken, 200},
		{"other namespace", "GET", "/v3/client/cs/config?namespaceId=other&groupName=APP&dataId=app.env", "", readerToken, 403},
		{"other group", "GET", "/v3/client/cs/config?groupName=OTHER&dataId=app.env", "", readerToken, 403},
		{"reader write", "POST", "/v3/console/cs/config", "groupName=APP&dataId=app.env&content=private-value", readerToken, 403},
		{"reader delete", "DELETE", "/v3/console/cs/config?groupName=APP&dataId=app.env", "", readerToken, 403},
		{"reader list", "GET", "/v3/console/cs/config/list", "", readerToken, 403},
		{"reader history", "GET", "/v3/console/cs/history", "", readerToken, 403},
		{"reader naming", "GET", "/v3/console/ns/service/list", "", readerToken, 403},
		{"missing scope", "POST", "/v3/console/cs/config", "content=private-value", adminToken, 400},
		{"bad form", "POST", "/v3/console/cs/config", "groupName=APP&dataId=app.env&content=%zz", adminToken, 400},
		{"bad downstream form", "POST", "/v3/admin/cs/config", "content=%zz", adminToken, 400},
		{"protected bootstrap", "POST", "/v3/auth/user/admin", "password=private-value", "", 401},
		{"admin publish", "POST", "/v3/console/cs/config", "groupName=APP&dataId=app.env&content=VALUE%3D2", adminToken, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(audit.Events())
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.status, rec.Body)
			}
			if tc.status >= 400 && len(audit.Events()) == before {
				t.Fatal("failed request has no audit event")
			}
		})
	}
	encoded, _ := json.Marshal(audit.Events())
	for _, sensitive := range []string{adminToken, readerToken, "invalid-sensitive-token", "private-value", "VALUE=2"} {
		if strings.Contains(string(encoded), sensitive) {
			t.Fatal("audit contains credential or content")
		}
	}
	if err := svc.DeleteRole("reader", "viewer"); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/v3/client/cs/config?groupName=APP&dataId=app.env", nil)
	req.Header.Set("Authorization", "Bearer "+readerToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("removed membership status=%d", rec.Code)
	}
}

func TestRequiredHTTPScopedWriterAndDeleteForm(t *testing.T) {
	svc, _, token := newAuthTestServices(t)
	if err := svc.CreateRole("writer", "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreatePermission("writer", authsvc.ConfigResource("prod", "APP", "app.env"), "w"); err != nil {
		t.Fatal(err)
	}
	bundle := NewServiceBundle()
	bundle.Auth, bundle.AuthRequired = svc, true
	h := NewHandlerWithServices("../..", bundle)
	form := url.Values{"namespaceId": {"prod"}, "groupName": {"APP"}, "dataId": {"app.env"}, "content": {"K=V"}, "accessToken": {token}}
	for _, method := range []string{"POST", "DELETE"} {
		req := httptest.NewRequest(method, "/v3/console/cs/config", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s status=%d body=%s", method, rec.Code, rec.Body)
		}
	}
	if _, err := bundle.Config.Get("prod", "APP", "app.env"); err == nil {
		t.Fatal("DELETE did not remove config")
	}
}

func TestSDKLoginAliasesUseUnwrappedResponse(t *testing.T) {
	bundle := NewServiceBundle()
	bundle.AuthRequired = true
	if _, err := bundle.Auth.BootstrapAdmin("custom-password"); err != nil {
		t.Fatal(err)
	}
	audit := &recordingAuditLogger{}
	bundle.AuditLogger = audit
	h := NewHandlerWithServices("../..", bundle)
	for _, path := range []string{"/v1/auth/users/login", "/nacos/v1/auth/users/login"} {
		req := httptest.NewRequest("POST", path, strings.NewReader("username=nacos&password=custom-password"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var result authsvc.LoginResult
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.AccessToken == "" || result.TokenTTL <= 0 {
			t.Fatalf("SDK login status=%d", rec.Code)
		}
		if _, err := bundle.Auth.VerifyToken(result.AccessToken); err != nil {
			t.Fatal(err)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("login token may be cached")
		}
	}
	if len(audit.Events()) != 2 {
		t.Fatalf("login audit events=%d", len(audit.Events()))
	}
}

func TestSDKLoginSharesThrottleAndFailedAudit(t *testing.T) {
	bundle := NewServiceBundle()
	bundle.AuthRequired = true
	if _, err := bundle.Auth.BootstrapAdmin("admin-password"); err != nil {
		t.Fatal(err)
	}
	audit := &recordingAuditLogger{}
	bundle.AuditLogger = audit
	throttle := NewLoginThrottle(1, time.Minute, time.Minute)
	h := NewHandlerWithServicesAndRegistry("../..", bundle, nil, nil, nil, throttle, "")
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/nacos/v1/auth/users/login", "username=nacos&password=wrong-password", 401},
		{"/v3/auth/user/login", "username=nacos&password=admin-password", 429},
		{"/v1/auth/users/login", "username=nacos&password=admin-password", 429},
		{"/v1/auth/users/login", "username=nacos&password=%zz", 400},
	} {
		before := len(audit.Events())
		req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s status=%d want=%d", tc.path, rec.Code, tc.status)
		}
		if len(audit.Events()) != before+1 {
			t.Fatal("login denial missing audit")
		}
	}
}

func TestRequiredHTTPSharedSnapshotTokenAcrossInstances(t *testing.T) {
	const secret = "shared-instance-signing-secret"
	a, b := NewServiceBundleWithAuthSecret(secret), NewServiceBundleWithAuthSecret(secret)
	a.AuthRequired, b.AuthRequired = true, true
	if _, err := a.Auth.BootstrapAdmin("initial-password"); err != nil {
		t.Fatal(err)
	}
	if err := a.Auth.UpdateUser("nacos", "changed-password"); err != nil {
		t.Fatal(err)
	}
	// A has a nonzero process-local revocation generation. B starts with
	// zero, but restores the same persisted credentials and signing key.
	snap, err := a.Auth.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var restored any
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if err := b.Auth.Restore(restored); err != nil {
		t.Fatal(err)
	}
	if err := a.Config.Publish(configsvc.PublishRequest{GroupName: "APP", DataID: "app.env", Content: "K=V"}); err != nil {
		t.Fatal(err)
	}
	sa := httptest.NewServer(NewHandlerWithServices("../..", a))
	defer sa.Close()
	sb := httptest.NewServer(NewHandlerWithServices("../..", b))
	defer sb.Close()
	response, err := http.PostForm(sb.URL+"/v3/auth/user/login", url.Values{"username": {"nacos"}, "password": {"changed-password"}})
	if err != nil {
		t.Fatal(err)
	}
	var login struct {
		Data authsvc.LoginResult `json:"data"`
	}
	err = json.NewDecoder(response.Body).Decode(&login)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || login.Data.AccessToken == "" {
		t.Fatalf("peer login status=%d err=%v", response.StatusCode, err)
	}
	request, _ := http.NewRequest("GET", sa.URL+"/v3/client/cs/config?groupName=APP&dataId=app.env", nil)
	request.Header.Set("Authorization", "Bearer "+login.Data.AccessToken)
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("token from peer rejected at source: %d", response.StatusCode)
	}
}
