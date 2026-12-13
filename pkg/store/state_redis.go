package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const stateCASAttempts = 64

type redisStateStore struct {
	client *redis.Client
	key    string
	codec  *stateCodec
}

// NewRedisStateStore uses the caller-owned Redis client without changing or
// closing it. Construct that client with ContextTimeoutEnabled: true and
// MaxRetries: -1. go-redis normalizes -1 to zero retries. Automatic retries
// must be disabled because a lost EXEC reply does not prove the write failed.
// Only WATCH conflicts are retried here, from newly loaded state.
func NewRedisStateStore(client *redis.Client, key string, opts StateOptions) (StateStore, error) {
	if client == nil || key == "" {
		return nil, errors.New("state store: Redis client and key are required")
	}
	if !client.Options().ContextTimeoutEnabled || client.Options().MaxRetries != 0 {
		return nil, errors.New("state store: Redis client requires ContextTimeoutEnabled=true and MaxRetries=-1")
	}
	codec, err := newStateCodec(opts)
	if err != nil {
		return nil, err
	}
	return &redisStateStore{client: client, key: key, codec: codec}, nil
}

func (s *redisStateStore) Load(ctx context.Context) (State, error) {
	if err := checkStateContext(ctx); err != nil {
		return State{}, err
	}
	raw, err := s.client.Get(ctx, s.key).Bytes()
	if err != nil {
		return State{}, stateRedisReadError(err)
	}
	return s.codec.decode(raw)
}

func (s *redisStateStore) Initialize(ctx context.Context, seed json.RawMessage) (State, error) {
	return s.change(ctx, true, seed, nil)
}

func (s *redisStateStore) Update(ctx context.Context, fn func(State) (json.RawMessage, error)) (State, error) {
	if fn == nil {
		return State{}, errors.New("state store: update callback is required")
	}
	return s.change(ctx, false, nil, fn)
}

func (s *redisStateStore) change(ctx context.Context, initialize bool, seed json.RawMessage, fn func(State) (json.RawMessage, error)) (State, error) {
	for attempt := 0; attempt < stateCASAttempts; attempt++ {
		if err := checkStateContext(ctx); err != nil {
			return State{}, err
		}
		var result State
		var callbackErr, operationErr error
		commitAttempted := false
		err := s.client.Watch(ctx, func(tx *redis.Tx) error {
			raw, err := tx.Get(ctx, s.key).Bytes()
			var current State
			if err == nil {
				current, err = s.codec.decode(raw)
			} else {
				err = stateRedisReadError(err)
			}
			if initialize {
				if !errors.Is(err, ErrStateNotFound) {
					result, operationErr = current, err
					return err
				}
				result = State{Revision: 1, Data: append(json.RawMessage(nil), seed...)}
			} else {
				if err != nil {
					operationErr = err
					return err
				}
				data, err := fn(copyState(current))
				if err != nil {
					callbackErr = err
					return err
				}
				if err := checkStateContext(ctx); err != nil {
					operationErr = err
					return err
				}
				if bytes.Equal(data, current.Data) {
					result = current
					return nil
				}
				if current.Revision == ^uint64(0) {
					operationErr = stateUnavailable("revision exhausted", nil)
					return operationErr
				}
				result = State{Revision: current.Revision + 1, Data: append(json.RawMessage(nil), data...)}
			}
			if err := checkStateContext(ctx); err != nil {
				operationErr = err
				return err
			}
			encoded, err := s.codec.encode(result)
			if err != nil {
				operationErr = err
				return err
			}
			commitAttempted = true
			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Set(ctx, s.key, encoded, 0)
				return nil
			})
			return err
		}, s.key)
		if callbackErr != nil {
			return State{}, callbackErr
		}
		if operationErr != nil {
			return State{}, operationErr
		}
		if err == nil {
			return copyState(result), nil
		}
		if commitAttempted && errors.Is(err, redis.TxFailedErr) {
			timer := time.NewTimer(time.Duration(attempt%8+1) * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return State{}, stateUnavailable("concurrent update canceled", ctx.Err())
			case <-timer.C:
			}
			continue
		}
		if !commitAttempted || stateRedisDefinitiveError(err) {
			return State{}, stateUnavailable("Redis state operation", err)
		}
		// No retry after a transport/protocol failure while committing. EXEC
		// may have succeeded even though its response did not reach us.
		return State{}, stateUncertain("Redis state commit", err)
	}
	return State{}, stateUnavailable("concurrent update retry limit reached", redis.TxFailedErr)
}

func checkStateContext(ctx context.Context) error {
	if ctx == nil {
		return stateUnavailable("context is required", nil)
	}
	if err := ctx.Err(); err != nil {
		return stateUnavailable("operation canceled", err)
	}
	return nil
}

func stateRedisReadError(err error) error {
	if errors.Is(err, redis.Nil) {
		return ErrStateNotFound
	}
	var reply redis.Error
	if errors.As(err, &reply) && strings.HasPrefix(reply.Error(), "WRONGTYPE ") {
		return ErrStateCorrupt
	}
	return stateUnavailable("read Redis state", err)
}

func stateRedisDefinitiveError(err error) bool {
	var reply redis.Error
	return errors.As(err, &reply)
}
