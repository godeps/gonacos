// Package cluster - Redis-based sync for multi-node clusters.
//
// In Redis mode, each node publishes data changes (config, instance) to a
// Redis pub/sub channel. Other nodes subscribe and apply the changes to
// their local in-memory state. Member discovery uses a Redis hash with
// per-member TTL keys that are refreshed by a heartbeat goroutine.
package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/godeps/gonacos/pkg/store"
	"github.com/redis/go-redis/v9"
)

// SyncEvent is a data change notification published to Redis.
type SyncEvent struct {
	Type    string `json:"type"`    // "config" | "instance" | "namespace"
	Action  string `json:"action"`  // "register" | "deregister" | "publish" | "delete" | "create"
	NodeID  string `json:"nodeId"`  // the node that originated the change
	Payload []byte `json:"payload"` // JSON-serialized data specific to the type
}

// SyncHandler is called by the subscriber when a remote event arrives.
// The handler must be idempotent: re-applying the same event should be safe.
type SyncHandler func(event SyncEvent) error

const (
	syncChannel     = "gonacos:sync"
	memberKeyPrefix = "gonacos:member:"
	memberSetKey    = "gonacos:members"
	memberTTL       = 10 * time.Second
)

// RedisSync coordinates pub/sub and member discovery via Redis.
type RedisSync struct {
	client      *redis.Client
	ownedClient bool // true when this RedisSync created the client and should close it on Stop
	nodeID      string
	member      Member
	handlers    []SyncHandler
	mu          sync.Mutex
	stopCh      chan struct{}
	stopped     bool
	started     bool
	pubsub      *redis.PubSub
}

// NewRedisSync creates a sync layer connected to the given Redis address.
// The created RedisSync owns the client and closes it on Stop.
func NewRedisSync(addr, nodeID string) (*RedisSync, error) {
	client := redis.NewClient(&redis.Options{Addr: addr, ContextTimeoutEnabled: true, MaxRetries: -1})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return &RedisSync{
		client:      client,
		ownedClient: true,
		nodeID:      nodeID,
		stopCh:      make(chan struct{}),
	}, nil
}

// NewRedisSyncWithClient creates a sync layer using an existing Redis client.
// The caller retains ownership of the client and is responsible for closing
// it. This is used when the persistence layer and the sync layer should share
// a single client.
func NewRedisSyncWithClient(client *redis.Client, nodeID string) (*RedisSync, error) {
	if client == nil {
		return nil, fmt.Errorf("nil redis client")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return &RedisSync{
		client:      client,
		ownedClient: false,
		nodeID:      nodeID,
		stopCh:      make(chan struct{}),
	}, nil
}

// RegisterHandler adds a handler for incoming sync events.
func (r *RedisSync) RegisterHandler(h SyncHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handlers = append(r.handlers, h)
}

// RegisterMember stores this node's member info in Redis with a TTL.
func (r *RedisSync) RegisterMember(m Member) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registerMemberLocked(ctx, m)
}

func (r *RedisSync) registerMemberLocked(ctx context.Context, m Member) error {
	if r.stopped {
		return errors.New("redis sync is stopped")
	}
	if m.ID == "" {
		m.ID = r.nodeID
	}
	m.UpdatedAt = time.Now()
	stored := cloneMember(&m)
	// Whether a node is self depends on the reader, not on the writer of
	// this shared record.
	stored.IsSelf = false
	data, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("marshal member: %w", err)
	}
	key := memberKeyPrefix + m.ID
	pipe := r.client.TxPipeline()
	pipe.Set(ctx, key, data, memberTTL)
	pipe.SAdd(ctx, memberSetKey, m.ID)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	r.member = *cloneMember(&m)
	return nil
}

// ListMembers returns current Redis membership for legacy callers.
func (r *RedisSync) ListMembers() ([]Member, error) {
	members, err := r.ListMembersContext(context.Background())
	if err != nil {
		return nil, err
	}
	out := make([]Member, 0, len(members))
	for _, member := range members {
		out = append(out, *member)
	}
	return out, nil
}

// ListMembersContext reports all active records. A failed read is not reported
// as a successful partial list, and expired member records are omitted.
func (r *RedisSync) ListMembersContext(ctx context.Context) ([]*Member, error) {
	if ctx == nil {
		return nil, memberReadFailure(errors.New("context is required"))
	}
	if err := ctx.Err(); err != nil {
		return nil, memberReadFailure(err)
	}
	ids, err := r.client.SMembers(ctx, memberSetKey).Result()
	if err != nil {
		return nil, memberReadFailure(err)
	}
	sort.Strings(ids)
	members := make([]*Member, 0, len(ids))
	for _, id := range ids {
		data, err := r.client.Get(ctx, memberKeyPrefix+id).Bytes()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			return nil, memberReadFailure(err)
		}
		var member Member
		if err := json.Unmarshal(data, &member); err != nil || member.ID != id || member.ID == "" {
			return nil, memberReadFailure(store.ErrStateCorrupt)
		}
		member.IsSelf = member.ID == r.nodeID
		members = append(members, &member)
	}
	return members, nil
}

// Publish sends a sync event to all subscribers.
func (r *RedisSync) Publish(event SyncEvent) error {
	event.NodeID = r.nodeID
	data, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal sync event: %w", err)
	}
	return r.client.Publish(context.Background(), syncChannel, data).Err()
}

// Start begins the subscription goroutine and the heartbeat goroutine.
func (r *RedisSync) Start() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return errors.New("redis sync is stopped")
	}
	if r.started {
		return nil
	}
	r.started = true
	pubsub := r.client.Subscribe(context.Background(), syncChannel)
	r.pubsub = pubsub
	go r.subscribeLoop(pubsub)
	go r.heartbeatLoop()
	return nil
}

func (r *RedisSync) subscribeLoop(pubsub *redis.PubSub) {
	ch := pubsub.Channel()
	for {
		select {
		case <-r.stopCh:
			_ = pubsub.Close()
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			var event SyncEvent
			if err := json.Unmarshal([]byte(msg.Payload), &event); err != nil {
				continue
			}
			// Don't re-apply our own events.
			if event.NodeID == r.nodeID {
				continue
			}
			r.mu.Lock()
			handlers := make([]SyncHandler, len(r.handlers))
			copy(handlers, r.handlers)
			r.mu.Unlock()
			for _, h := range handlers {
				_ = h(event)
			}
		}
	}
}

func (r *RedisSync) heartbeatLoop() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C:
			_ = r.refreshMember()
		}
	}
}

// Stop shuts down the sync goroutines and removes this member from Redis.
// If this RedisSync owns the client (created via NewRedisSync), the client is
// closed; otherwise (NewRedisSyncWithClient) the caller retains ownership.
func (r *RedisSync) Stop() error {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return nil
	}
	r.stopped = true
	close(r.stopCh)
	memberID, pubsub := r.member.ID, r.pubsub
	r.mu.Unlock()
	var subscriptionErr error
	if pubsub != nil {
		subscriptionErr = pubsub.Close()
		if errors.Is(subscriptionErr, redis.ErrClosed) {
			subscriptionErr = nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var memberErr error
	if memberID != "" {
		pipe := r.client.TxPipeline()
		pipe.Del(ctx, memberKeyPrefix+memberID)
		pipe.SRem(ctx, memberSetKey, memberID)
		_, memberErr = pipe.Exec(ctx)
	}
	var clientErr error
	if r.ownedClient {
		clientErr = r.client.Close()
	}
	return errors.Join(subscriptionErr, memberErr, clientErr)
}

// Serialize a heartbeat with registration and Stop. An in-flight heartbeat
// cannot recreate a member after Stop has removed it.
func (r *RedisSync) refreshMember() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || r.member.ID == "" {
		return nil
	}
	return r.registerMemberLocked(ctx, r.member)
}
