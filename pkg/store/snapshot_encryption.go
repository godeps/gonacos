package store

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	encryptedSnapshotVersion    = "gonacos/encrypted-snapshot/v1"
	snapshotEncryptionAlgorithm = "AES-256-GCM"
	snapshotNonceSize           = 12
	snapshotTagSize             = 16
)

var (
	// ErrInvalidSnapshotEncryptionKey means SetEncryptionKey received a key
	// whose length is not 32 bytes. The previously configured key is unchanged.
	ErrInvalidSnapshotEncryptionKey = errors.New("snapshot encryption key must contain exactly 32 bytes")
	// ErrSnapshotEncryptionKeyRequired means the stored snapshot is encrypted
	// but this persistence instance has no decryption key configured.
	ErrSnapshotEncryptionKeyRequired = errors.New("snapshot encryption key is required to load encrypted state")
	// ErrSnapshotDecryptionFailed means authentication failed. A wrong key and
	// modified ciphertext cannot be distinguished and are reported identically.
	ErrSnapshotDecryptionFailed = errors.New("snapshot decryption failed: incorrect key or modified data")
	// ErrInvalidEncryptedSnapshot means stored data cannot be decoded, or its
	// encrypted envelope uses an unsupported or malformed format. Empty stored
	// values are errors too; only an absent key/file represents a fresh start.
	ErrInvalidEncryptedSnapshot = errors.New("invalid snapshot encoding")
)

// encryptedSnapshot is the versioned persistence representation. The original
// Envelope remains unchanged for Coordinator and backup/export callers. The
// byte fields are base64 encoded by encoding/json; only encrypted bytes are
// stored here. Version and algorithm are also bound to the GCM authentication
// tag through additional authenticated data.
type encryptedSnapshot struct {
	Version    string `json:"version"`
	Algorithm  string `json:"algorithm"`
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

type snapshotEncryption struct {
	aead cipher.AEAD
}

// SetEncryptionKey enables AES-256-GCM encryption for snapshots written to
// Redis and to the optional disk dump. Configure it before Load or Save. The
// key must contain exactly 32 random bytes; it is copied by the AES cipher, so
// the caller may reuse its slice. An invalid key leaves the current key intact.
// Leave this method uncalled to preserve plaintext persistence.
//
// Existing plaintext snapshots remain readable to allow migration. The next
// successful Save encrypts the current Redis value and disk dump. Historical
// dump rotations, external Redis backups, and exported backups are NOT rewritten
// or encrypted automatically. Keep the key separately from those backups;
// encrypted state cannot be recovered without it. This is not a key rotation API.
func (p *RedisPersistence) SetEncryptionKey(key []byte) error {
	if len(key) != 32 {
		return ErrInvalidSnapshotEncryptionKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return fmt.Errorf("create snapshot cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return fmt.Errorf("create snapshot AEAD: %w", err)
	}
	p.encryptionMu.Lock()
	p.encryption = &snapshotEncryption{aead: aead}
	p.encryptionMu.Unlock()
	return nil
}

func (p *RedisPersistence) snapshotEncryption() *snapshotEncryption {
	p.encryptionMu.RLock()
	defer p.encryptionMu.RUnlock()
	return p.encryption
}

func snapshotAssociatedData() []byte {
	return []byte(encryptedSnapshotVersion + "\x00" + snapshotEncryptionAlgorithm)
}

func (p *RedisPersistence) encryptSnapshot(data []byte) ([]byte, error) {
	enc := p.snapshotEncryption()
	if enc == nil {
		return data, nil
	}
	nonce := make([]byte, enc.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate snapshot nonce: %w", err)
	}
	env := encryptedSnapshot{
		Version:    encryptedSnapshotVersion,
		Algorithm:  snapshotEncryptionAlgorithm,
		Nonce:      nonce,
		Ciphertext: enc.aead.Seal(nil, nonce, data, snapshotAssociatedData()),
	}
	return json.Marshal(env)
}

func (p *RedisPersistence) decryptSnapshot(data []byte) ([]byte, error) {
	// Inspect only the outer object to distinguish old plaintext snapshots.
	// Invalid JSON must never be interpreted as a missing/empty snapshot.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("%w: expected a JSON object", ErrInvalidEncryptedSnapshot)
	}
	var version string
	if err := json.Unmarshal(fields["version"], &version); err != nil {
		return nil, fmt.Errorf("%w: missing or invalid version", ErrInvalidEncryptedSnapshot)
	}
	_, hasServices := fields["services"]
	_, hasAlgorithm := fields["algorithm"]
	_, hasNonce := fields["nonce"]
	_, hasCiphertext := fields["ciphertext"]
	if hasServices && !hasAlgorithm && !hasNonce && !hasCiphertext &&
		!strings.HasPrefix(version, "gonacos/encrypted-snapshot/") {
		return data, nil
	}

	var env encryptedSnapshot
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&env); err != nil {
		return nil, fmt.Errorf("%w: malformed encrypted envelope", ErrInvalidEncryptedSnapshot)
	}
	if env.Version != encryptedSnapshotVersion {
		return nil, fmt.Errorf("%w: unsupported encrypted version", ErrInvalidEncryptedSnapshot)
	}
	if env.Algorithm != snapshotEncryptionAlgorithm {
		return nil, fmt.Errorf("%w: unsupported encryption algorithm", ErrInvalidEncryptedSnapshot)
	}
	if len(env.Nonce) != snapshotNonceSize || len(env.Ciphertext) < snapshotTagSize {
		return nil, fmt.Errorf("%w: invalid nonce or ciphertext length", ErrInvalidEncryptedSnapshot)
	}
	enc := p.snapshotEncryption()
	if enc == nil {
		return nil, ErrSnapshotEncryptionKeyRequired
	}
	plaintext, err := enc.aead.Open(nil, env.Nonce, env.Ciphertext, snapshotAssociatedData())
	if err != nil {
		return nil, ErrSnapshotDecryptionFailed
	}
	return plaintext, nil
}
