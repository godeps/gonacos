package app

import (
	"encoding/json"
	"testing"

	configsvc "github.com/godeps/gonacos/pkg/config"
	"github.com/godeps/gonacos/pkg/protocol/grpc"
)

func TestConfigSubscriptionKeysDoNotCollide(t *testing.T) {
	if configKey("a:b", "c", "d") == configKey("a", "b:c", "d") {
		t.Fatal("ambiguous config key")
	}
	registry := grpc.NewConnectionRegistry()
	service := configsvc.NewService()
	push := NewPushService(registry, service, nil)
	push.InstallCallbacks()
	got := 0
	registry.Register("client", func(grpc.Payload) error { got++; return nil })
	push.TrackConfigSubscription("client", "a:b", "c", "d", true)
	push.TrackConfigSubscription("client", "a", "b:c", "d", true)
	push.TrackConfigSubscription("client", "a:b", "c", "d", false)
	if err := service.Publish(configsvc.PublishRequest{NamespaceID: "a", GroupName: "b:c", DataID: "d", Content: "value"}); err != nil {
		t.Fatal(err)
	}
	if got != 1 {
		t.Fatalf("unsubscribing a different scope removed the subscription: pushes=%d", got)
	}
}

func TestConfigNotificationsPreserveSDKPublicNamespace(t *testing.T) {
	registry := grpc.NewConnectionRegistry()
	service := configsvc.NewService()
	push := NewPushService(registry, service, nil)
	push.InstallCallbacks()
	got := make(map[string]string)
	for _, tc := range []struct{ connection, tenant string }{{"empty", ""}, {"explicit", "public"}} {
		registry.Register(tc.connection, func(payload grpc.Payload) error {
			var body struct {
				Tenant string `json:"tenant"`
			}
			if err := json.Unmarshal(payload.Body.Value, &body); err != nil {
				t.Error(err)
			}
			got[tc.connection] = body.Tenant
			return nil
		})
		push.TrackConfigSubscription(tc.connection, tc.tenant, "G", "D", true)
	}
	if err := service.Publish(configsvc.PublishRequest{NamespaceID: "public", GroupName: "G", DataID: "D", Content: "value"}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["empty"] != "" || got["explicit"] != "public" {
		t.Fatalf("notification tenant aliases: %v", got)
	}
	adapter := configGRPCAdapter{service: service, push: push}
	result, err := adapter.BatchListenFromGRPC([]byte(`{"listen":true,"configListenContexts":[{"tenant":"","group":"G","dataId":"D","md5":""}]}`), "empty", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	changed := result.(map[string]any)["changedConfigs"].([]map[string]string)
	if len(changed) != 1 || changed[0]["tenant"] != "" {
		t.Fatalf("listen tenant alias: %v", changed)
	}
}
