package store

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

const stateRecordVersion = "gonacos/state/v1"

type stateRecordBody struct {
	Version  string `json:"version"`
	Name     string `json:"name"`
	Revision uint64 `json:"revision"`
	Encoding string `json:"encoding"`
	Nonce    []byte `json:"nonce,omitempty"`
	Payload  []byte `json:"payload"`
}

type stateRecord struct {
	stateRecordBody
	Checksum string `json:"sha256"`
	MAC      string `json:"hmac,omitempty"`
}

type stateCodec struct {
	name    string
	aead    cipher.AEAD
	hmacKey []byte
}

func newStateCodec(opts StateOptions) (*stateCodec, error) {
	if strings.TrimSpace(opts.Name) == "" || !utf8.ValidString(opts.Name) || strings.ContainsRune(opts.Name, '\x00') {
		return nil, errors.New("state store: Name must be non-empty valid text")
	}
	c := &stateCodec{name: opts.Name, hmacKey: append([]byte(nil), opts.HMACKey...)}
	if len(opts.EncryptionKey) != 0 {
		if len(opts.EncryptionKey) != 32 {
			return nil, errors.New("state store: encryption key must contain 32 bytes")
		}
		block, err := aes.NewCipher(opts.EncryptionKey)
		if err != nil {
			return nil, err
		}
		c.aead, err = cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
	}
	return c, nil
}

func stateAssociatedData(body stateRecordBody) []byte {
	// Payload and nonce are authenticated by GCM itself; these fields bind
	// the record to a logical store, format, revision, and encryption mode.
	data, _ := json.Marshal(struct {
		Version  string
		Name     string
		Revision uint64
		Encoding string
	}{body.Version, body.Name, body.Revision, body.Encoding})
	return data
}

func (c *stateCodec) encode(s State) ([]byte, error) {
	if s.Revision == 0 || !json.Valid(s.Data) {
		return nil, errors.New("state store: revision and JSON data must be valid")
	}
	body := stateRecordBody{
		Version: stateRecordVersion, Name: c.name, Revision: s.Revision,
		Encoding: "json", Payload: append([]byte(nil), s.Data...),
	}
	if c.aead != nil {
		body.Encoding = "AES-256-GCM"
		body.Nonce = make([]byte, c.aead.NonceSize())
		if _, err := io.ReadFull(rand.Reader, body.Nonce); err != nil {
			return nil, stateUnavailable("generate encryption nonce", err)
		}
		body.Payload = c.aead.Seal(nil, body.Nonce, s.Data, stateAssociatedData(body))
	}
	canonical, _ := json.Marshal(body)
	sum := sha256.Sum256(canonical)
	record := stateRecord{stateRecordBody: body, Checksum: hex.EncodeToString(sum[:])}
	if len(c.hmacKey) != 0 {
		mac := hmac.New(sha256.New, c.hmacKey)
		_, _ = mac.Write(canonical)
		record.MAC = hex.EncodeToString(mac.Sum(nil))
	}
	return json.Marshal(record)
}

func (c *stateCodec) decode(raw []byte) (State, error) {
	var record stateRecord
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return State{}, ErrStateCorrupt
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return State{}, ErrStateCorrupt
	}
	if record.Version != stateRecordVersion || record.Name != c.name || record.Revision == 0 {
		return State{}, ErrStateCorrupt
	}
	canonical, _ := json.Marshal(record.stateRecordBody)
	sum := sha256.Sum256(canonical)
	checksum, err := hex.DecodeString(record.Checksum)
	if err != nil || !hmac.Equal(checksum, sum[:]) {
		return State{}, ErrStateCorrupt
	}
	if len(c.hmacKey) != 0 {
		mac := hmac.New(sha256.New, c.hmacKey)
		_, _ = mac.Write(canonical)
		got, err := hex.DecodeString(record.MAC)
		if err != nil || !hmac.Equal(got, mac.Sum(nil)) {
			return State{}, ErrStateCorrupt
		}
	} else if record.MAC != "" {
		return State{}, ErrStateCorrupt
	}
	var data []byte
	switch record.Encoding {
	case "json":
		if c.aead != nil || len(record.Nonce) != 0 {
			return State{}, ErrStateCorrupt
		}
		data = record.Payload
	case "AES-256-GCM":
		if c.aead == nil || len(record.Nonce) != c.aead.NonceSize() {
			return State{}, ErrStateCorrupt
		}
		data, err = c.aead.Open(nil, record.Nonce, record.Payload, stateAssociatedData(record.stateRecordBody))
		if err != nil {
			return State{}, ErrStateCorrupt
		}
	default:
		return State{}, ErrStateCorrupt
	}
	if !json.Valid(data) {
		return State{}, ErrStateCorrupt
	}
	return State{Revision: record.Revision, Data: append(json.RawMessage(nil), data...)}, nil
}
