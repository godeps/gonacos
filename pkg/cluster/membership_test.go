package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/godeps/gonacos/pkg/store"
	"github.com/redis/go-redis/v9"
)

func TestMemberProviderReadsLiveStateWithoutServiceLocks(t *testing.T) {
	s := NewService(ModeRedis, "127.0.0.1", 8848, 9848, 9849)
	if err := s.SetLocalMember(Member{ID: "node-b", IP: "127.0.0.1", Port: 41002}); err != nil {
		t.Fatal(err)
	}
	provided := []*Member{
		{ID: "node-c", IP: "127.0.0.1", Port: 41003, IsSelf: true},
		{ID: "node-b", IP: "127.0.0.1", Port: 41002, IsSelf: true, Metadata: map[string]string{"key": "original"}},
		{ID: "node-a", IP: "127.0.0.1", Port: 41001, IsSelf: true},
	}
	s.SetMemberProvider(func(ctx context.Context) ([]*Member, error) {
		// A provider must be able to inspect service state without deadlocking.
		if s.Mode() != ModeRedis || s.Self().ID != "node-b" {
			return nil, errors.New("wrong local identity")
		}
		return provided, ctx.Err()
	})
	members, err := s.ListMembersContext(context.Background())
	if err != nil || len(members) != 3 {
		t.Fatalf("members=%+v err=%v", members, err)
	}
	for i, member := range members {
		if member.ID != fmt.Sprintf("node-%c", 'a'+i) || member.IsSelf != (member.ID == "node-b") {
			t.Fatalf("member identity or self flag is wrong: %+v", member)
		}
	}
	members[1].Metadata["key"] = "changed"
	if provided[1].Metadata["key"] != "original" {
		t.Fatal("member list exposed provider-owned mutable metadata")
	}
	if len(s.ListMembers()) != 1 {
		t.Fatal("authoritative discovery overwrote the legacy local member cache")
	}
	provided = provided[:2]
	if members, err = s.ListMembersContext(context.Background()); err != nil || len(members) != 2 {
		t.Fatalf("provider result was cached: %d %v", len(members), err)
	}
	s.SetMemberProvider(func(context.Context) ([]*Member, error) {
		return nil, errors.New("private backend failure")
	})
	if _, err := s.ListMembersContext(context.Background()); !errors.Is(err, store.ErrStateUnavailable) || strings.Contains(err.Error(), "private") {
		t.Fatalf("provider error not propagated safely: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.ListMembersContext(ctx); !errors.Is(err, context.Canceled) || !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("canceled member read = %v", err)
	}
}

func TestUpdateNodesAndLoaderMetricsDoNotNestLocks(t *testing.T) {
	s := NewService(ModeCluster, "", 0, 0, 0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for n := range 4 {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				for range 100 {
					if n%2 == 0 {
						_, _ = s.UpdateNodes([]Member{{ID: "peer", IP: "127.0.0.2", Port: 8848}})
					} else {
						_ = s.LoaderMetrics()
						_ = s.Self()
						_ = s.Mode()
					}
				}
			}(n)
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("UpdateNodes or LoaderMetrics deadlocked")
	}
	members := s.ListMembers()
	if len(members) != 2 {
		t.Fatalf("member replacement lost self: %+v", members)
	}
}

func newMemberSync(t *testing.T, addr, id string) *RedisSync {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: addr, ContextTimeoutEnabled: true, MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	syncer, err := NewRedisSyncWithClient(client, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syncer.Stop() })
	return syncer
}

func TestRedisMemberDiscoveryExpiryErrorsAndSelfFlags(t *testing.T) {
	backend := miniredis.RunT(t)
	a := newMemberSync(t, backend.Addr(), "node-a")
	b := newMemberSync(t, backend.Addr(), "node-b")
	// Empty ID is normalized before it is saved for heartbeats and cleanup.
	if err := a.RegisterMember(Member{IP: "127.0.0.1", Port: 41001, IsSelf: true}); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterMember(Member{ID: "node-b", IP: "127.0.0.1", Port: 41002, IsSelf: true}); err != nil {
		t.Fatal(err)
	}
	for _, syncer := range []*RedisSync{a, b} {
		members, err := syncer.ListMembersContext(context.Background())
		if err != nil || len(members) != 2 {
			t.Fatalf("live membership = %+v %v", members, err)
		}
		for _, member := range members {
			if member.IsSelf != (member.ID == syncer.nodeID) {
				t.Fatalf("shared isSelf flag leaked across nodes: %+v", member)
			}
		}
	}
	backend.FastForward(memberTTL + time.Second)
	if err := a.refreshMember(); err != nil {
		t.Fatal(err)
	}
	members, err := a.ListMembersContext(context.Background())
	if err != nil || len(members) != 1 || members[0].ID != "node-a" {
		t.Fatalf("expired member remained active: %+v %v", members, err)
	}
	backend.Set(memberKeyPrefix+"node-a", "invalid-json")
	if _, err := a.ListMembersContext(context.Background()); !errors.Is(err, store.ErrStateCorrupt) || !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("malformed record returned a successful partial list: %v", err)
	}
	if err := a.refreshMember(); err != nil {
		t.Fatal(err)
	}
	backend.SetError("ERR backend unavailable")
	if _, err := a.ListMembersContext(context.Background()); !errors.Is(err, store.ErrStateUnavailable) {
		t.Fatalf("backend failure returned a successful list: %v", err)
	}
	backend.SetError("")
	if err := a.Stop(); err != nil {
		t.Fatal(err)
	}
	if backend.Exists(memberKeyPrefix + "node-a") {
		t.Fatal("Stop did not remove normalized member ID")
	}
}

func TestRedisRegisterHeartbeatAndStopAreSerialized(t *testing.T) {
	backend := miniredis.RunT(t)
	syncer := newMemberSync(t, backend.Addr(), "node-a")
	if err := syncer.RegisterMember(Member{ID: "node-a", IP: "127.0.0.1", Port: 41001}); err != nil {
		t.Fatal(err)
	}
	if err := syncer.Start(); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for n := range 100 {
			_ = syncer.RegisterMember(Member{ID: "node-a", IP: "127.0.0.1", Port: 41001,
				Metadata: map[string]string{"revision": fmt.Sprint(n)}})
			if n == 20 {
				close(started)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 100 {
			_ = syncer.refreshMember()
		}
	}()
	<-started
	if err := syncer.Stop(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if backend.Exists(memberKeyPrefix + "node-a") {
		t.Fatal("an in-flight heartbeat recreated a stopped member")
	}
	if err := syncer.RegisterMember(Member{ID: "node-a"}); err == nil {
		t.Fatal("registration after Stop succeeded")
	}
	if err := syncer.Start(); err == nil {
		t.Fatal("restart after Stop succeeded")
	}
}
