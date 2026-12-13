package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/godeps/gonacos/pkg/app"
	"github.com/godeps/gonacos/pkg/store"
	"github.com/redis/go-redis/v9"
)

const durableManifestVersion = "gonacos/durable-services/v1"

type durableManifest struct {
	Version  string   `json:"version"`
	Services []string `json:"services"`
}

func validateDurableManifest(state store.State) error {
	var manifest durableManifest
	if err := json.Unmarshal(state.Data, &manifest); err != nil ||
		manifest.Version != durableManifestVersion ||
		len(manifest.Services) != 2 || manifest.Services[0] != "auth" || manifest.Services[1] != "config" {
		return fmt.Errorf("%w: invalid durable services manifest", store.ErrStateCorrupt)
	}
	return nil
}

// attachDurableServices imports a legacy snapshot only once. A manifest with
// missing auth/config state is a recovery error, never a fresh bootstrap.
func attachDurableServices(ctx context.Context, bundle *app.ServiceBundle, client *redis.Client, standalone bool, o options, encryptionKey []byte) error {
	open := func(name string) (store.StateStore, error) {
		opts := store.StateOptions{Name: name, EncryptionKey: encryptionKey, HMACKey: []byte(o.resolveSnapshotHMACKey())}
		if standalone {
			return store.NewFileStateStore(filepath.Join(o.resolveDataDir(), "state", name+".json"), opts)
		}
		return store.NewRedisStateStore(client, "gonacos:state:"+name, opts)
	}
	manifestStore, err := open("manifest")
	if err != nil {
		return err
	}
	manifest, err := manifestStore.Load(ctx)
	initialize := errors.Is(err, store.ErrStateNotFound)
	if err != nil && !initialize {
		return fmt.Errorf("load durable manifest: %w", err)
	}
	if !initialize {
		if err := validateDurableManifest(manifest); err != nil {
			return err
		}
	}
	authStore, err := open("auth")
	if err != nil {
		return err
	}
	configStore, err := open("config")
	if err != nil {
		return err
	}
	if err := bundle.Auth.AttachStateStore(ctx, authStore, initialize); err != nil {
		return fmt.Errorf("load durable identity state: %w", err)
	}
	if err := bundle.Config.AttachStateStore(ctx, configStore, initialize); err != nil {
		return fmt.Errorf("load durable configuration state: %w", err)
	}
	if initialize {
		seed, err := json.Marshal(durableManifest{Version: durableManifestVersion, Services: []string{"auth", "config"}})
		if err != nil {
			return err
		}
		manifest, err = manifestStore.Initialize(ctx, seed)
		if err != nil {
			return fmt.Errorf("save durable manifest: %w", err)
		}
		if err := validateDurableManifest(manifest); err != nil {
			return err
		}
	}
	return nil
}

// Pub/Sub is only a wakeup hint. Reading committed state also recovers changes
// whose hints were missed while a node was disconnected.
func startStateRefresh(bundle *app.ServiceBundle, logger Logger, interval time.Duration) func() {
	if interval <= 0 {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		failed := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refreshCtx, stop := context.WithTimeout(ctx, 5*time.Second)
				err := bundle.Config.RefreshState(refreshCtx)
				stop()
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					if !failed {
						logger.Warnf("configuration state refresh unavailable: %v", err)
					}
					failed = true
				} else {
					if failed {
						logger.Infof("configuration state refresh recovered")
					}
					failed = false
				}
			}
		}
	}()
	return func() { once.Do(func() { cancel(); <-done }) }
}
