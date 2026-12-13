package app

import (
	"errors"
	"net/http"

	"github.com/godeps/gonacos/pkg/protocol"
	"github.com/godeps/gonacos/pkg/store"
)

func isStateFailure(err error) bool {
	return errors.Is(err, store.ErrStateUnavailable) ||
		errors.Is(err, store.ErrStateNotFound) || errors.Is(err, store.ErrStateCorrupt)
}

func stateFailureMessage(err error) string {
	if errors.Is(err, store.ErrStateCommitUncertain) {
		return "state update outcome is uncertain; read current state before retrying"
	}
	return "state storage is unavailable"
}

func writeStateFailure(w http.ResponseWriter, err error) bool {
	if !isStateFailure(err) {
		return false
	}
	w.Header().Set("Retry-After", "1")
	protocol.WriteError(w, http.StatusServiceUnavailable, protocol.Error{
		Code: http.StatusServiceUnavailable, Message: stateFailureMessage(err),
	})
	return true
}

// Store diagnostics stay internal; RPC errors must not echo backend replies.
func safeStateRPCError(err error) error {
	if isStateFailure(err) {
		return stateRPCError{cause: err}
	}
	return err
}

// stateRPCError retains classification while exposing only a safe wire message.
type stateRPCError struct{ cause error }

func (e stateRPCError) Error() string          { return stateFailureMessage(e.cause) }
func (e stateRPCError) Unwrap() error          { return e.cause }
func (e stateRPCError) ResponseErrorCode() int { return http.StatusServiceUnavailable }
