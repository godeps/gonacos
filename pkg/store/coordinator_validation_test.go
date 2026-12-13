package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type coordinatorValidationService struct {
	key         string
	value       any
	snapshotFn  func() (any, error)
	validateFn  func(any) error
	restoreFn   func(any) error
	snapshots   int
	validations int
	restores    int
}

func (s *coordinatorValidationService) SnapshotKey() string { return s.key }
func (s *coordinatorValidationService) Snapshot() (any, error) {
	s.snapshots++
	if s.snapshotFn != nil {
		return s.snapshotFn()
	}
	return s.value, nil
}
func (s *coordinatorValidationService) ValidateSnapshot(value any) error {
	s.validations++
	if s.validateFn != nil {
		return s.validateFn(value)
	}
	return nil
}
func (s *coordinatorValidationService) Restore(value any) error {
	s.restores++
	if s.restoreFn != nil {
		return s.restoreFn(value)
	}
	s.value = value
	return nil
}

type coordinatorContextService struct {
	*coordinatorValidationService
	snapshotContextFn func(context.Context) (any, error)
	restoreContextFn  func(context.Context, any) error
	refreshContextFn  func(context.Context) error
}

func (s *coordinatorContextService) SnapshotContext(ctx context.Context) (any, error) {
	if s.snapshotContextFn != nil {
		return s.snapshotContextFn(ctx)
	}
	return s.Snapshot()
}
func (s *coordinatorContextService) RestoreContext(ctx context.Context, value any) error {
	if s.restoreContextFn != nil {
		return s.restoreContextFn(ctx, value)
	}
	return s.Restore(value)
}
func (s *coordinatorContextService) RefreshState(ctx context.Context) error {
	if s.refreshContextFn != nil {
		return s.refreshContextFn(ctx)
	}
	return nil
}

func TestCoordinatorSnapshotFailureDoesNotReturnPartialEnvelope(t *testing.T) {
	failure := errors.New("service state unavailable")
	coord := NewCoordinator()
	first := &coordinatorValidationService{key: "a", value: "valid state"}
	last := &coordinatorValidationService{key: "z", snapshotFn: func() (any, error) { return nil, failure }}
	coord.Register(first)
	coord.Register(last)
	env, err := coord.Snapshot()
	if env != nil || !errors.Is(err, failure) {
		t.Fatalf("failed service produced a partial successful backup: envelope=%v error=%v", env, err)
	}
	if first.snapshots != 1 || last.snapshots != 1 {
		t.Fatal("fixture did not exercise failure after an earlier successful service")
	}
}

func TestCoordinatorSnapshotFailurePreservesSavedSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshot.json")
	persistence, fake, client, cleanup := newTestPersistence(t, path)
	defer cleanup()
	ctx := context.Background()
	fake.setData("saved state")
	if err := persistence.Save(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("later service failed")
	persistence.coord.Register(&coordinatorValidationService{
		key: "z", snapshotFn: func() (any, error) { return nil, failure },
	})
	fake.setData("unsaved change")
	if err := persistence.Save(ctx); !errors.Is(err, failure) {
		t.Fatalf("Save did not preserve the service failure: %v", err)
	}
	onDisk, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(onDisk, before) {
		t.Fatal("failed snapshot overwrote the disk backup")
	}
	inRedis, err := client.Get(ctx, snapshotKey).Bytes()
	if err != nil || !bytes.Equal(inRedis, before) {
		t.Fatal("failed snapshot overwrote the Redis backup")
	}
}

func TestCoordinatorRestoreValidatesBeforeChangingAnyService(t *testing.T) {
	rejected := errors.New("invalid later service")
	coord := NewCoordinator()
	first := &coordinatorValidationService{key: "a", value: "first original"}
	last := &coordinatorValidationService{
		key: "z", value: "last original", validateFn: func(any) error { return rejected },
	}
	coord.Register(first)
	coord.Register(last)
	err := coord.Restore(&Envelope{
		Version: EnvelopeVersion, Services: map[string]any{"a": "first replacement", "z": "invalid replacement"},
	})
	if !errors.Is(err, rejected) {
		t.Fatalf("validation error was lost: %v", err)
	}
	if first.validations != 1 || last.validations != 1 {
		t.Fatal("not all earlier validation steps were exercised")
	}
	if first.restores != 0 || last.restores != 0 || first.value != "first original" || last.value != "last original" {
		t.Fatal("validation of a later service ran after live state had already changed")
	}
}

func TestCoordinatorRestorePreparesStoresBeforeChangingServices(t *testing.T) {
	coord := NewCoordinator()
	first := &coordinatorValidationService{key: "a", value: "original"}
	last := &coordinatorContextService{
		coordinatorValidationService: &coordinatorValidationService{key: "z", value: "original"},
		refreshContextFn:             func(context.Context) error { return ErrStateUnavailable },
	}
	coord.Register(first)
	coord.Register(last)
	err := coord.Restore(&Envelope{
		Version: EnvelopeVersion, Services: map[string]any{"a": "replacement", "z": "replacement"},
	})
	if !errors.Is(err, ErrStateUnavailable) || first.restores != 0 || last.restores != 0 {
		t.Fatalf("unavailable durable store was detected after another restore: %v", err)
	}
}

func TestCoordinatorRejectsCanceledEmptyOperations(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	coord := NewCoordinator()
	if env, err := coord.SnapshotContext(ctx); env != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("empty snapshot ignored cancellation: %v", err)
	}
	if err := coord.RestoreContext(ctx, &Envelope{Version: EnvelopeVersion, Services: map[string]any{}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("empty restore ignored cancellation: %v", err)
	}
}

func TestCoordinatorSnapshotChecksCancellationAfterLastService(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coord := NewCoordinator()
	coord.Register(&coordinatorValidationService{
		key: "last", snapshotFn: func() (any, error) {
			cancel()
			return "captured just before cancellation", nil
		},
	})
	if env, err := coord.SnapshotContext(ctx); env != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("last service cancellation produced a successful snapshot: %v", err)
	}
}

func TestCoordinatorForwardsContextToServices(t *testing.T) {
	t.Run("snapshot", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		coord := NewCoordinator()
		called := false
		coord.Register(&coordinatorContextService{
			coordinatorValidationService: &coordinatorValidationService{key: "contextual"},
			snapshotContextFn: func(received context.Context) (any, error) {
				called = true
				if received != ctx {
					t.Error("SnapshotContext received a replacement context")
				}
				cancel()
				return nil, received.Err()
			},
		})
		if env, err := coord.SnapshotContext(ctx); !called || env != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("service snapshot cancellation was not propagated: %v", err)
		}
	})
	t.Run("restore", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		coord := NewCoordinator()
		called := false
		coord.Register(&coordinatorContextService{
			coordinatorValidationService: &coordinatorValidationService{key: "contextual"},
			restoreContextFn: func(received context.Context, _ any) error {
				called = true
				if received != ctx {
					t.Error("RestoreContext received a replacement context")
				}
				cancel()
				return received.Err()
			},
		})
		err := coord.RestoreContext(ctx, &Envelope{Version: EnvelopeVersion, Services: map[string]any{"contextual": "replacement"}})
		if !called || !errors.Is(err, context.Canceled) {
			t.Fatalf("service restore cancellation was not propagated: %v", err)
		}
	})
}

func TestPeriodicSnapshotCancellationReachesActiveService(t *testing.T) {
	for _, throughStop := range []bool{false, true} {
		name := "parent"
		if throughStop {
			name = "stop"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := make(chan struct{}, 1)
			observedCancellation := make(chan struct{})
			release := make(chan struct{})
			coord := NewCoordinator()
			coord.Register(&coordinatorContextService{
				coordinatorValidationService: &coordinatorValidationService{key: "waiting"},
				snapshotContextFn: func(received context.Context) (any, error) {
					select {
					case started <- struct{}{}:
					default:
					}
					select {
					case <-received.Done():
						close(observedCancellation)
						return nil, received.Err()
					case <-release:
						return nil, errors.New("test released a snapshot that ignored cancellation")
					}
				},
			})
			// No Redis operation can occur: the active service always returns
			// an error after observing cancellation or the failure cleanup.
			persistence := NewRedisPersistence(nil, coord, "")
			stop := persistence.StartPeriodic(ctx, time.Millisecond)
			defer func() { cancel(); close(release); stop() }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("periodic snapshot did not start")
			}
			stopped := make(chan struct{})
			if !throughStop {
				cancel()
				select {
				case <-observedCancellation:
				case <-time.After(2 * time.Second):
					t.Fatal("parent cancellation did not reach the active service")
				}
			}
			go func() {
				stop()
				close(stopped)
			}()
			select {
			case <-stopped:
			case <-time.After(2 * time.Second):
				t.Fatal("periodic stop did not cancel the active service context")
			}
		})
	}
}
