package store

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const authenticatedSnapshotVersion = "gonacos/authenticated-snapshot/v1"

var ErrSnapshotAuthenticationKeyRequired = errors.New("snapshot authentication key is required")

// authenticatedSnapshot keeps the payload and its authentication tag in one
// atomic file replacement. Payload may itself be an encrypted snapshot.
type authenticatedSnapshot struct {
	Version string          `json:"version"`
	Payload json.RawMessage `json:"payload"`
	HMAC    string          `json:"hmac"`
}

func snapshotMAC(key, payload []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(authenticatedSnapshotVersion + "\x00"))
	_, _ = mac.Write(payload)
	return mac.Sum(nil)
}

func (p *RedisPersistence) authenticateSnapshot(data []byte) ([]byte, error) {
	if len(p.hmacKey) == 0 {
		return data, nil
	}
	// Marshal RawMessage exactly as the outer envelope will: it compacts
	// whitespace and escapes HTML-sensitive characters and Unicode line
	// separators. Signing only json.Compact output would authenticate
	// different bytes when the outer Marshal applies those escapes.
	payload, err := json.Marshal(json.RawMessage(data))
	if err != nil {
		return nil, fmt.Errorf("encode authenticated snapshot: %w", err)
	}
	return json.Marshal(authenticatedSnapshot{
		Version: authenticatedSnapshotVersion,
		Payload: payload,
		HMAC:    hex.EncodeToString(snapshotMAC(p.hmacKey, payload)),
	})
}

// unwrapSnapshot returns the verified payload and whether it used the inline
// authentication format. Only legacy disk snapshots use the .hmac sidecar.
func (p *RedisPersistence) unwrapSnapshot(data []byte) ([]byte, bool, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		if len(p.hmacKey) != 0 {
			return nil, false, ErrSnapshotTampered
		}
		return data, false, nil // The snapshot decoder reports malformed data.
	}
	var version string
	_ = json.Unmarshal(fields["version"], &version)
	_, hasMAC := fields["hmac"]
	_, hasPayload := fields["payload"]
	if !strings.HasPrefix(version, "gonacos/authenticated-snapshot/") && !hasMAC && !hasPayload {
		return data, false, nil
	}
	var env authenticatedSnapshot
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&env); err != nil || env.Version != authenticatedSnapshotVersion || len(env.Payload) == 0 {
		return nil, true, ErrSnapshotTampered
	}
	if len(p.hmacKey) == 0 {
		return nil, true, ErrSnapshotAuthenticationKeyRequired
	}
	mac, err := hex.DecodeString(env.HMAC)
	if err != nil || len(mac) != sha256.Size || !hmac.Equal(mac, snapshotMAC(p.hmacKey, env.Payload)) {
		return nil, true, ErrSnapshotTampered
	}
	return append([]byte(nil), env.Payload...), true, nil
}
