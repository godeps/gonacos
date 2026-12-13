package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/godeps/gonacos/pkg/app"
	"github.com/godeps/gonacos/pkg/auth"
	grpcsrv "github.com/godeps/gonacos/pkg/protocol/grpc"
	"github.com/godeps/gonacos/pkg/store"
)

type authGuardAudit struct{ events []app.AuditEvent }

func (a *authGuardAudit) Log(e app.AuditEvent) { a.events = append(a.events, e) }

func TestRequiredGRPCConfigScopesAndAudit(t *testing.T) {
	svc := auth.NewService()
	if _, err := svc.BootstrapAdmin("admin-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateUser("reader", "reader-password"); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreateRole("reader", "reader"); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreatePermission("reader", "public:APP:config/*", "r"); err != nil {
		t.Fatal(err)
	}
	login, err := svc.Login("reader", "reader-password")
	if err != nil {
		t.Fatal(err)
	}
	adminLogin, err := svc.Login("nacos", "admin-password")
	if err != nil {
		t.Fatal(err)
	}
	audit := &authGuardAudit{}
	guard := &requiredAuthGuard{auth: svc, audit: audit}
	for _, tc := range []struct {
		name, kind, body, token string
		code                    int
	}{
		{"anonymous", "ConfigQueryRequest", `{"group":"APP","dataId":"a.env"}`, "", grpcsrv.StatusUnauthenticated},
		{"bad token", "ConfigQueryRequest", `{"group":"APP","dataId":"a.env"}`, "sensitive-invalid-token", grpcsrv.StatusUnauthenticated},
		{"public default", "ConfigQueryRequest", `{"group":"APP","dataId":"a.env"}`, login.AccessToken, 0},
		{"explicit public", "ConfigQueryRequest", `{"tenant":"public","group":"APP","dataId":"a.env"}`, login.AccessToken, 0},
		{"other tenant", "ConfigQueryRequest", `{"tenant":"prod","group":"APP","dataId":"a.env"}`, login.AccessToken, grpcsrv.StatusPermissionDenied},
		{"other group", "ConfigQueryRequest", `{"group":"OTHER","dataId":"a.env"}`, login.AccessToken, grpcsrv.StatusPermissionDenied},
		{"reader publish", "ConfigPublishRequest", `{"group":"APP","dataId":"a.env","content":"private-content"}`, login.AccessToken, grpcsrv.StatusPermissionDenied},
		{"reader remove", "ConfigRemoveRequest", `{"group":"APP","dataId":"a.env"}`, login.AccessToken, grpcsrv.StatusPermissionDenied},
		{"missing scope", "ConfigQueryRequest", `{}`, login.AccessToken, grpcsrv.StatusInvalidArgument},
		{"invalid json", "ConfigPublishRequest", `{`, login.AccessToken, grpcsrv.StatusInvalidArgument},
		{"listen allowed", "ConfigBatchListenRequest", `{"listen":true,"configListenContexts":[{"group":"APP","dataId":"a.env"}]}`, login.AccessToken, 0},
		{"mixed listen", "ConfigBatchListenRequest", `{"listen":true,"configListenContexts":[{"group":"APP","dataId":"a.env"},{"tenant":"prod","group":"APP","dataId":"a.env"}]}`, login.AccessToken, grpcsrv.StatusPermissionDenied},
		{"malformed listen", "ConfigBatchListenRequest", `{"configListenContexts":[{}]}`, login.AccessToken, grpcsrv.StatusInvalidArgument},
		{"batch publish admin", "ConfigBatchPublishRequest", `{"configs":[]}`, adminLogin.AccessToken, 0},
		{"batch publish reader", "ConfigBatchPublishRequest", `{"configs":[]}`, login.AccessToken, grpcsrv.StatusPermissionDenied},
		{"naming reader", "ServiceListRequest", `{}`, login.AccessToken, grpcsrv.StatusPermissionDenied},
		{"naming admin", "ServiceListRequest", `{}`, adminLogin.AccessToken, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(audit.events)
			err := guard.authorizeRequest(context.Background(), "/Request/request", grpcsrv.Payload{Metadata: grpcsrv.Metadata{Type: tc.kind, Headers: map[string]string{"accessToken": tc.token}}, Body: grpcsrv.Any{Value: []byte(tc.body)}})
			if tc.code == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var status *grpcsrv.StatusError
			if !errors.As(err, &status) || status.Code != tc.code {
				t.Fatalf("error=%v want code=%d", err, tc.code)
			}
			var responseErr *grpcsrv.ResponseError
			if !errors.As(err, &responseErr) {
				t.Fatalf("known business request returned transport error: %v", err)
			}
			var body struct {
				ResultCode int  `json:"resultCode"`
				ErrorCode  int  `json:"errorCode"`
				Success    bool `json:"success"`
			}
			if err := json.Unmarshal(responseErr.Response.Body.Value, &body); err != nil {
				t.Fatal(err)
			}
			wantError := 403
			if tc.code == grpcsrv.StatusInvalidArgument {
				wantError = 400
			}
			if body.ResultCode != 500 || body.ErrorCode != wantError || body.Success {
				t.Fatalf("invalid business failure: %s", responseErr.Response.Body.Value)
			}
			if len(audit.events) != before+1 || audit.events[before].Result != app.AuditResultFailure {
				t.Fatal("missing failed audit event")
			}
		})
	}
	for _, kind := range []string{"ConnectionSetupRequest", "HealthCheckRequest", "ConfigChangeNotifyResponse", "NotifySubscriberResponse"} {
		if err := guard.authorizeRequest(context.Background(), "/BiRequestStream/requestBiStream", grpcsrv.Payload{Metadata: grpcsrv.Metadata{Type: kind}}); err != nil {
			t.Fatalf("control %s: %v", kind, err)
		}
	}
	guard.credentials = map[string]connectionCredential{"transport-test": {username: "reader", token: login.AccessToken}}
	if !guard.allowPush("transport-test", "", "APP", "a.env") {
		t.Fatal("valid subscription denied")
	}
	if guard.allowPush("transport-test", "prod", "APP", "a.env") {
		t.Fatal("cross namespace push allowed")
	}
	if err := svc.DeleteRole("reader", "reader"); err != nil {
		t.Fatal(err)
	}
	if guard.allowPush("transport-test", "", "APP", "a.env") {
		t.Fatal("push after role removal allowed")
	}
	guard.credentials["transport-admin"] = connectionCredential{username: "nacos", token: adminLogin.AccessToken}
	if !guard.allowServicePush("transport-admin", "", "", "") {
		t.Fatal("admin naming push denied")
	}
	if err := svc.UpdateUser("nacos", "new-admin-password"); err != nil {
		t.Fatal(err)
	}
	if guard.allowServicePush("transport-admin", "", "", "") {
		t.Fatal("naming push after password change allowed")
	}
	guard.forget("transport-test")
	if _, exists := guard.credentials["transport-test"]; exists {
		t.Fatal("connection credential retained")
	}
	encoded, _ := json.Marshal(audit.events)
	for _, secret := range []string{login.AccessToken, adminLogin.AccessToken, "private-content", "sensitive-invalid-token"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatal("secret leaked to audit")
		}
	}
}

func TestAuthAndSnapshotKeyOptions(t *testing.T) {
	t.Setenv("GONACOS_AUTH_REQUIRED", "")
	var o options
	if o.resolveAuthRequired() {
		t.Fatal("embedded default changed")
	}
	t.Setenv("GONACOS_AUTH_REQUIRED", "true")
	if !o.resolveAuthRequired() {
		t.Fatal("auth env ignored")
	}
	WithAuthRequired(false)(&o)
	if o.resolveAuthRequired() {
		t.Fatal("explicit false ignored")
	}
	o = options{}
	t.Setenv("GONACOS_AUTH_REQUIRED", "typo")
	if !o.resolveAuthRequired() {
		t.Fatal("invalid auth env enabled anonymous access")
	}
	t.Setenv("GONACOS_ADMIN_PASSWORD", "environment-password")
	if o.resolveAdminPassword() != "environment-password" {
		t.Fatal("password env ignored")
	}
	WithAdminPassword("option-password")(&o)
	if o.resolveAdminPassword() != "option-password" {
		t.Fatal("password option ignored")
	}
	key := []byte("0123456789abcdef0123456789abcdef")
	t.Setenv("GONACOS_SNAPSHOT_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(key))
	resolved, err := o.resolveSnapshotEncryptionKey()
	if err != nil || string(resolved) != string(key) {
		t.Fatalf("env key: %v", err)
	}
	WithSnapshotEncryptionKey(key)(&o)
	key[0] = 'x'
	resolved, err = o.resolveSnapshotEncryptionKey()
	if err != nil || resolved[0] != '0' {
		t.Fatal("option key was not copied")
	}
	resolved[0] = 'y'
	resolved, _ = o.resolveSnapshotEncryptionKey()
	if resolved[0] != '0' {
		t.Fatal("returned key aliases option state")
	}
	WithSnapshotEncryptionKey([]byte{})(&o)
	if _, err := o.resolveSnapshotEncryptionKey(); !errors.Is(err, store.ErrInvalidSnapshotEncryptionKey) {
		t.Fatalf("invalid option: %v", err)
	}
	for _, encoded := range []string{"secret-invalid-key!", base64.StdEncoding.EncodeToString([]byte("too-short"))} {
		o = options{}
		t.Setenv("GONACOS_SNAPSHOT_ENCRYPTION_KEY", encoded)
		_, err := o.resolveSnapshotEncryptionKey()
		if err == nil || strings.Contains(err.Error(), encoded) {
			t.Fatal("bad key accepted or exposed")
		}
	}
}

func TestRequiredServerBootstrapAndRestore(t *testing.T) {
	t.Setenv("GONACOS_ADMIN_PASSWORD", "")
	t.Setenv("GONACOS_SNAPSHOT_ENCRYPTION_KEY", "")
	dir := t.TempDir()
	base := []Option{WithAddr("127.0.0.1:0"), WithGRPCAddr("127.0.0.1:0"), WithDataDir(dir), WithRoot("../.."), WithAuthRequired(true)}
	if srv, err := New(base...); err == nil {
		_ = srv.Shutdown(context.Background())
		t.Fatal("strict first start accepted default password")
	}
	first, err := New(append(base, WithAdminPassword("initial-password"))...)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Services().AuthRequired || first.grpcSrv.AuthorizeRequest == nil || first.grpcSrv.ObserveRequest == nil {
		t.Fatal("required auth not wired")
	}
	if _, err := first.Services().Auth.Login("nacos", "nacos"); err == nil {
		t.Fatal("legacy default password accepted")
	}
	if _, err := first.Services().Auth.Login("nacos", "initial-password"); err != nil {
		t.Fatal(err)
	}
	if err := first.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	second, err := New(base...)
	if err != nil {
		t.Fatalf("restore needs no password: %v", err)
	}
	defer second.Shutdown(context.Background())
	if _, err := second.Services().Auth.Login("nacos", "initial-password"); err != nil {
		t.Fatal(err)
	}
}

func TestEncryptedSnapshotStartupFailsWithoutCorrectKey(t *testing.T) {
	t.Setenv("GONACOS_SNAPSHOT_ENCRYPTION_KEY", "")
	t.Setenv("GONACOS_AUTH_REQUIRED", "false")
	dir := t.TempDir()
	base := []Option{WithAddr("127.0.0.1:0"), WithGRPCAddr("127.0.0.1:0"), WithDataDir(dir), WithRoot("../.."), WithStrictSnapshot(false)}
	key := []byte("0123456789abcdef0123456789abcdef")
	first, err := New(append(base, WithSnapshotEncryptionKey(key))...)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "snapshot.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		key  []byte
		want error
	}{
		{"missing", nil, store.ErrSnapshotEncryptionKeyRequired},
		{"wrong", []byte("abcdef0123456789abcdef0123456789"), store.ErrSnapshotDecryptionFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := append([]Option{}, base...)
			if tc.key != nil {
				opts = append(opts, WithSnapshotEncryptionKey(tc.key))
			}
			server, err := New(opts...)
			if err == nil {
				_ = server.Shutdown(context.Background())
				t.Fatal("unsafe startup succeeded")
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("error=%v want=%v", err, tc.want)
			}
			after, _ := os.ReadFile(path)
			if string(after) != string(before) {
				t.Fatal("failed startup overwrote snapshot")
			}
		})
	}
}

// The Nacos response type is not always Request -> Response. In particular,
// listen and service-query failures must decode into the SDK's expected types.
func TestRequiredGRPCRejectionResponseTypes(t *testing.T) {
	guard := &requiredAuthGuard{auth: auth.NewService()}
	for _, tc := range []struct{ requestType, responseType string }{
		{"ConfigQueryRequest", "ConfigQueryResponse"},
		{"ConfigPublishRequest", "ConfigPublishResponse"},
		{"ConfigRemoveRequest", "ConfigRemoveResponse"},
		{"ConfigBatchPublishRequest", "ConfigBatchPublishResponse"},
		{"ConfigBatchListenRequest", "ConfigChangeBatchListenResponse"},
		{"InstanceRequest", "InstanceResponse"},
		{"BatchInstanceRequest", "BatchInstanceResponse"},
		{"SubscribeServiceRequest", "SubscribeServiceResponse"},
		{"ServiceQueryRequest", "QueryServiceResponse"},
		{"ServiceListRequest", "ServiceListResponse"},
		{"NotifySubscriberRequest", "NotifySubscriberResponse"},
		{"PromptRequest", "PromptResponse"},
		{"SkillRequest", "SkillResponse"},
	} {
		t.Run(tc.requestType, func(t *testing.T) {
			req := grpcsrv.Payload{Metadata: grpcsrv.Metadata{Type: tc.requestType},
				Body: grpcsrv.Any{Value: []byte(`{"requestId":"request-1"}`)}}
			err := guard.authorizeRequest(context.Background(), "/Request/request", req)
			var responseErr *grpcsrv.ResponseError
			if !errors.As(err, &responseErr) || responseErr.Response.Metadata.Type != tc.responseType {
				t.Fatalf("response error = %#v; want %s", err, tc.responseType)
			}
			var response struct {
				RequestID string `json:"requestId"`
			}
			if err := json.Unmarshal(responseErr.Response.Body.Value, &response); err != nil || response.RequestID != "request-1" {
				t.Fatalf("request ID lost: %s, %v", responseErr.Response.Body.Value, err)
			}
		})
	}
	for _, tc := range []struct{ method, requestType string }{
		{"/BiRequestStream/requestBiStream", "ConfigQueryRequest"},
		{"/RequestStream/requestStream", "ConfigQueryRequest"},
		{"/Other/request", "ConfigQueryRequest"},
		{"/Request/request", "UnknownRequest"},
	} {
		err := guard.authorizeRequest(context.Background(), tc.method,
			grpcsrv.Payload{Metadata: grpcsrv.Metadata{Type: tc.requestType}})
		var responseErr *grpcsrv.ResponseError
		var statusErr *grpcsrv.StatusError
		if errors.As(err, &responseErr) || !errors.As(err, &statusErr) {
			t.Fatalf("%s %s: expected transport rejection, got %v", tc.method, tc.requestType, err)
		}
	}
}
