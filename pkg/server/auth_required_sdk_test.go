package server

import (
	"context"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	configsvc "github.com/godeps/gonacos/pkg/config"

	"github.com/nacos-group/nacos-sdk-go/v2/clients"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/config_client"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

// Exercise the official SDK's HTTP login, authenticated gRPC operations, and
// streaming notifications against real sockets. Snapshot fallback is disabled
// so a cached value cannot disguise an authorization failure.
func TestRequiredAuthOfficialSDK(t *testing.T) {
	t.Setenv("GONACOS_SNAPSHOT_ENCRYPTION_KEY", "")
	srv, err := New(WithAddr("127.0.0.1:0"), WithGRPCAddr("127.0.0.1:0"), WithRoot("../.."),
		WithDataDir(t.TempDir()), WithAuthRequired(true), WithAdminPassword("sdk-admin-password"))
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range []struct{ user, role, action string }{{"sdk-writer", "writer", "rw"}, {"sdk-reader", "reader", "r"}} {
		if _, err := srv.bundle.Auth.CreateUser(account.user, "sdk-user-password"); err != nil {
			t.Fatal(err)
		}
		if err := srv.bundle.Auth.CreateRole(account.role, account.user); err != nil {
			t.Fatal(err)
		}
		if err := srv.bundle.Auth.CreatePermission(account.role, "public:APP:config/*", account.action); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("server did not stop")
		}
	})
	_, httpPort, _ := net.SplitHostPort(srv.HTTPAddr())
	_, grpcPort, _ := net.SplitHostPort(srv.GRPCAddr())
	hp, _ := strconv.ParseUint(httpPort, 10, 64)
	gp, _ := strconv.ParseUint(grpcPort, 10, 64)
	// The SDK constructor logs a failed initial login without returning its
	// error. A successful remote read is the readiness condition; neither
	// returning from NewConfigClient nor a login audit event proves that
	// the SDK actually received and installed the access token.
	loginProbe := vo.ConfigParam{Group: "APP", DataId: "auth-readiness.env"}
	if err := srv.bundle.Config.Publish(configsvc.PublishRequest{
		GroupName: loginProbe.Group, DataID: loginProbe.DataId, Content: "ready",
	}); err != nil {
		t.Fatal(err)
	}
	newClient := func(username, password string) config_client.IConfigClient {
		t.Helper()
		dir := t.TempDir()
		client, err := clients.NewConfigClient(vo.NacosClientParam{
			ServerConfigs: []constant.ServerConfig{{IpAddr: "127.0.0.1", Port: hp, GrpcPort: gp}},
			ClientConfig: &constant.ClientConfig{Username: username, Password: password, NamespaceId: "",
				// Keep the production bcrypt cost: under -race its login can
				// take several seconds while other package tests also run.
				TimeoutMs: 30_000, NotLoadCacheAtStart: true, DisableUseSnapShot: true, UpdateCacheWhenEmpty: true,
				CacheDir: filepath.Join(dir, "cache"), LogDir: filepath.Join(dir, "log"), LogLevel: "error"},
		})
		if err != nil {
			t.Fatalf("SDK client %q: %v", username, err)
		}
		t.Cleanup(client.CloseClient)
		if username != "" {
			deadline := time.NewTimer(time.Minute)
			defer deadline.Stop()
			retry := time.NewTicker(100 * time.Millisecond)
			defer retry.Stop()
			for {
				value, err := client.GetConfig(loginProbe)
				if err == nil && value == "ready" {
					break
				}
				select {
				case <-deadline.C:
					t.Fatalf("SDK client %q did not become authenticated: %v", username, err)
				case <-retry.C:
				}
			}
		}
		return client
	}
	writer := newClient("sdk-writer", "sdk-user-password")
	reader := newClient("sdk-reader", "sdk-user-password")
	anonymous := newClient("", "")
	param := vo.ConfigParam{Group: "APP", DataId: "app.env", Content: "VALUE=1", Type: "text"}
	if ok, err := writer.PublishConfig(param); err != nil || !ok {
		t.Fatalf("writer publish ok=%v err=%v", ok, err)
	}
	if value, err := reader.GetConfig(param); err != nil || value != "VALUE=1" {
		t.Fatalf("reader get=%q err=%v", value, err)
	}
	if _, err := anonymous.GetConfig(param); err == nil {
		t.Fatal("anonymous SDK read succeeded")
	}
	if _, err := reader.GetConfig(vo.ConfigParam{Group: "OTHER", DataId: "app.env"}); err == nil {
		t.Fatal("cross-group SDK read succeeded")
	}
	if ok, err := reader.PublishConfig(param); err == nil || ok {
		t.Fatalf("reader publish ok=%v err=%v", ok, err)
	}
	if ok, err := reader.DeleteConfig(param); err == nil || ok {
		t.Fatalf("reader delete ok=%v err=%v", ok, err)
	}
	// Permission failures must leave the shared SDK connection usable. The
	// same client will also keep its background listen RPCs active below.
	if value, err := reader.GetConfig(param); err != nil || value != "VALUE=1" {
		t.Fatalf("reader after denied operations=%q err=%v", value, err)
	}
	changes := make(chan string, 16)
	if err := reader.ListenConfig(vo.ConfigParam{Group: param.Group, DataId: param.DataId, OnChange: func(_, _, _, value string) {
		select {
		case changes <- value:
		default:
		}
	}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(srv.bundle.Config.ListenersByConfig("public", "APP", "app.env")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("SDK subscription was not registered")
		}
		time.Sleep(20 * time.Millisecond)
	}
	param.Content = "VALUE=2"
	if ok, err := writer.PublishConfig(param); err != nil || !ok {
		t.Fatalf("update ok=%v err=%v", ok, err)
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
waitUpdate:
	for {
		select {
		case value := <-changes:
			if value == "VALUE=2" {
				break waitUpdate
			}
		case <-timer.C:
			t.Fatal("authenticated SDK did not receive config update")
		}
	}
	if err := srv.bundle.Auth.DeleteRole("reader", "sdk-reader"); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.GetConfig(param); err == nil {
		t.Fatal("old SDK token still reads after role removal")
	}
	if ok, err := reader.PublishConfig(param); err == nil || ok {
		t.Fatal("old SDK token still writes after role removal")
	}
	param.Content = "VALUE=3"
	if ok, err := writer.PublishConfig(param); err != nil || !ok {
		t.Fatalf("post-revoke update ok=%v err=%v", ok, err)
	}
	timer.Reset(700 * time.Millisecond)
waitRevoked:
	for {
		select {
		case value := <-changes:
			if value == "VALUE=3" {
				t.Fatal("revoked subscriber received new content")
			}
		case <-timer.C:
			break waitRevoked
		}
	}
	// Regranting the role must allow both foreground reads and the existing
	// listener to resume on this client, without reconstructing the client.
	if err := srv.bundle.Auth.CreateRole("reader", "sdk-reader"); err != nil {
		t.Fatal(err)
	}
	if value, err := reader.GetConfig(param); err != nil || value != "VALUE=3" {
		t.Fatalf("reader after role restoration=%q err=%v", value, err)
	}
	param.Content = "VALUE=4"
	if ok, err := writer.PublishConfig(param); err != nil || !ok {
		t.Fatalf("post-restore update ok=%v err=%v", ok, err)
	}
	timer.Reset(5 * time.Second)
	for {
		select {
		case value := <-changes:
			if value == "VALUE=4" {
				if ok, err := writer.DeleteConfig(param); err != nil || !ok {
					t.Fatalf("writer delete ok=%v err=%v", ok, err)
				}
				return
			}
		case <-timer.C:
			t.Fatal("SDK listener did not resume after role restoration")
		}
	}
}
