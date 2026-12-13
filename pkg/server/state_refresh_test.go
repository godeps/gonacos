package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/godeps/gonacos/pkg/app"
	"github.com/godeps/gonacos/pkg/config"
	"github.com/godeps/gonacos/pkg/store"
)

func TestStateRefreshRecoversMissedConfigNotification(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "config.json")
	open := func(initialize bool) *config.Service {
		backend, err := store.NewFileStateStore(path, store.StateOptions{Name: "config"})
		if err != nil {
			t.Fatal(err)
		}
		svc := config.NewService()
		t.Cleanup(svc.Stop)
		if err := svc.AttachStateStore(ctx, backend, initialize); err != nil {
			t.Fatal(err)
		}
		return svc
	}
	publisher, subscriber := open(true), open(false)
	notified := make(chan string, 1)
	subscriber.SetPushFunc(func(_, _, dataID string) {
		select {
		case notified <- dataID:
		default:
		}
	})
	// No Pub/Sub connection is installed. Only the periodic state reader can
	// observe this committed write and notify the subscriber.
	stop := startStateRefresh(&app.ServiceBundle{Config: subscriber}, newStdLogger(ErrorLevel), 5*time.Millisecond)
	defer stop()
	req := config.PublishRequest{NamespaceID: "public", GroupName: "DEFAULT_GROUP", DataID: "missed", Content: "current"}
	if err := publisher.PublishContext(ctx, req); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-notified:
		if id != req.DataID {
			t.Fatalf("notification = %q", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("committed write was not recovered without Pub/Sub")
	}
	// A late event from an older publisher must not replace the committed data.
	stale := req
	stale.Content = "obsolete"
	if err := subscriber.ApplyRemotePublishContext(ctx, stale); err != nil {
		t.Fatal(err)
	}
	item, err := subscriber.GetContext(ctx, req.NamespaceID, req.GroupName, req.DataID)
	if err != nil || item.Content != req.Content {
		t.Fatalf("current config = %+v, %v", item, err)
	}
	stop()
	stop()
}
