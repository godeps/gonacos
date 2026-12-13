package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/godeps/gonacos/pkg/observability"
	"github.com/redis/go-redis/v9"
)

// snapshotKey is the Redis key under which the full backup envelope is stored.
// Storing the envelope as a single JSON blob is simpler than per-service keys
// and reuses the existing Coordinator serialization.
const snapshotKey = "gonacos:snapshot"

// RedisPersistence saves and loads the backup envelope to/from Redis. When
// dumpPath is set (standalone mode with embedded Redis), the envelope is also
// mirrored to a disk file so state survives process restarts even though
// miniredis itself is in-memory.
//
// Disk writes are atomic (temp file + rename) so a crash mid-write cannot
// corrupt the dump file. When backupCount > 0, the previous N snapshots are
// retained as snapshot.1.json, snapshot.2.json, ... so a corrupted or
// accidentally-erased latest snapshot can be recovered from the prior one.
type RedisPersistence struct {
	client      *redis.Client
	coord       *Coordinator
	dumpPath    string
	backupCount int

	// metrics is optional — when nil, metrics calls are no-ops. Wired in
	// by [server.New] via SetMetricsRegistry. Tracked here rather than at
	// the call site so the periodic ticker can record outcomes without
	// the caller wiring each call.
	metrics *observability.Registry

	// hmacKey authenticates the stored snapshot in a self-contained envelope.
	// Legacy disk dumps with a .hmac sidecar remain readable. New saves do
	// not require two file replacements to update data and its tag.
	hmacKey []byte

	// encryption is optional. It protects the same stored bytes in Redis
	// and on disk; the HMAC, when enabled, authenticates those ciphertext
	// bytes. The cipher is immutable after construction.
	encryptionMu sync.RWMutex
	encryption   *snapshotEncryption

	// saveMu serializes Save and Load so snapshot writes, disk rotation,
	// and restoring/repopulating the Redis value cannot interleave.
	saveMu sync.Mutex
}

// NewRedisPersistence constructs a persistence layer. dumpPath may be empty
// to disable disk mirroring (cluster mode with external Redis that has its
// own persistence). backupCount defaults to 0 (no rotation); use
// [RedisPersistence.SetBackupCount] to enable.
func NewRedisPersistence(client *redis.Client, coord *Coordinator, dumpPath string) *RedisPersistence {
	return &RedisPersistence{
		client:   client,
		coord:    coord,
		dumpPath: dumpPath,
	}
}

// SetBackupCount configures how many prior snapshots to retain on disk.
// When n > 0, each Save copies the existing dump into <dumpPath>.1 and
// moves earlier backup generations toward <dumpPath>.n (replacing the oldest)
// before writing the new snapshot. The main dump remains present throughout.
// When n <= 0 (default), no rotation occurs and the dump file is replaced in place.
func (p *RedisPersistence) SetBackupCount(n int) {
	if n < 0 {
		n = 0
	}
	p.backupCount = n
}

// SetMetricsRegistry wires a Prometheus metrics registry. When set, Save
// and Load record:
//
//   - gonacos_snapshot_saves_total{result="success|failure"} — counter
//   - gonacos_snapshot_loads_total{result="success|failure"} — counter
//   - gonacos_snapshot_save_duration_seconds — histogram (1ms-10s buckets)
//   - gonacos_last_snapshot_save_timestamp_seconds — gauge, unix seconds
//
// The gauge is the alerting signal: alert on `time() - last_save > 2*interval`
// to catch a stuck periodic loop. The result="failure" counter is the data-
// loss signal: a sustained failure rate means state won't survive restart.
//
// Nil registry is allowed — metrics calls become no-ops, preserving backward
// compatibility for embedders that don't wire observability.
func (p *RedisPersistence) SetMetricsRegistry(r *observability.Registry) {
	p.metrics = r
}

// SetHMACKey configures authentication for newly saved Redis and disk
// snapshots. The payload and its tag are written in one envelope, so a crash
// cannot pair new data with an old tag. Legacy unsigned snapshots and legacy
// disk sidecars remain readable for migration. An authenticated envelope
// requires its original key; missing or incorrect keys reject loading.
// Configure this before serving requests. The key is copied.
func (p *RedisPersistence) SetHMACKey(key []byte) {
	if len(key) == 0 {
		p.hmacKey = nil
		return
	}
	cp := make([]byte, len(key))
	copy(cp, key)
	p.hmacKey = cp
}

// ErrSnapshotTampered is returned by Load when the dump file's HMAC does
// not match the computed HMAC of the dump bytes. This indicates the file
// was modified outside gonacos — either by an attacker replacing it to
// inject state (e.g., a malicious admin account), or by a corrupted
// backup/restore pipeline. The dump is NOT loaded; the operator must
// investigate before retrying.
var ErrSnapshotTampered = errors.New("snapshot dump tampered: HMAC mismatch")

// recordSaveResult increments the save counter and observes the duration.
// Best-effort: a nil registry or a malformed result string is silently
// dropped — metrics must not break the actual save call.
func (p *RedisPersistence) recordSaveResult(result string, duration time.Duration) {
	if p.metrics == nil {
		return
	}
	p.metrics.Counter("gonacos_snapshot_saves_total", map[string]string{"result": result}).Inc()
	p.metrics.Histogram("gonacos_snapshot_save_duration_seconds", nil,
		[]float64{1, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000},
	).Observe(duration.Milliseconds())
	if result == "success" {
		p.metrics.Gauge("gonacos_last_snapshot_save_timestamp_seconds", nil).Set(time.Now().Unix())
	}
}

// recordLoadResult increments the load counter. Duration is not tracked
// separately because load only happens once at startup — the histogram
// would have a single observation per process lifetime, which is not useful.
func (p *RedisPersistence) recordLoadResult(result string) {
	if p.metrics == nil {
		return
	}
	p.metrics.Counter("gonacos_snapshot_loads_total", map[string]string{"result": result}).Inc()
}

// Save snapshots all registered services and writes the envelope to the Redis
// key. When dumpPath is set, the envelope is also written to disk so the
// embedded Redis can be repopulated on next startup. If SetEncryptionKey was
// called, both destinations receive the same AES-256-GCM envelope. Concurrent
// Save calls are serialized so periodic and shutdown saves cannot interleave
// their rotation/write steps.
func (p *RedisPersistence) Save(ctx context.Context) error {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()

	start := time.Now()
	env, err := p.coord.SnapshotContext(ctx)
	if err != nil {
		p.recordSaveResult("failure", time.Since(start))
		return fmt.Errorf("snapshot: %w", err)
	}
	data, err := json.Marshal(env)
	if err != nil {
		p.recordSaveResult("failure", time.Since(start))
		return fmt.Errorf("marshal envelope: %w", err)
	}
	data, err = p.encryptSnapshot(data)
	if err != nil {
		p.recordSaveResult("failure", time.Since(start))
		return fmt.Errorf("encrypt snapshot: %w", err)
	}
	data, err = p.authenticateSnapshot(data)
	if err != nil {
		p.recordSaveResult("failure", time.Since(start))
		return fmt.Errorf("authenticate snapshot: %w", err)
	}
	if err := p.client.Set(ctx, snapshotKey, data, 0).Err(); err != nil {
		p.recordSaveResult("failure", time.Since(start))
		return fmt.Errorf("redis set snapshot: %w", err)
	}
	if p.dumpPath != "" {
		if err := ctx.Err(); err != nil {
			p.recordSaveResult("failure", time.Since(start))
			return err
		}
		if p.backupCount > 0 {
			if err := rotateDumpFile(p.dumpPath, p.backupCount); err != nil {
				p.recordSaveResult("failure", time.Since(start))
				return fmt.Errorf("rotate snapshot backups: %w", err)
			}
		}
		if err := writeDumpFile(p.dumpPath, data); err != nil {
			p.recordSaveResult("failure", time.Since(start))
			return fmt.Errorf("write dump: %w", err)
		}

	}
	p.recordSaveResult("success", time.Since(start))
	return nil
}

// Load reads the envelope from the Redis key and restores all registered
// services. If the Redis key is missing and dumpPath is set, the envelope is
// loaded from disk and pushed into Redis so subsequent reads find it. A
// missing snapshot (fresh start) is not an error. An existing empty, malformed,
// or unauthenticatable encrypted snapshot is an error and is never restored or
// copied from disk into Redis. Valid legacy plaintext remains readable even
// when encryption is enabled; Save converts the current snapshot to ciphertext.
//
// When an HMAC key is configured (via SetHMACKey) and a sibling .hmac file
// exists alongside the dump, the dump's HMAC is verified before
// unmarshalling. A mismatch returns ErrSnapshotTampered and the dump is
// NOT loaded — the operator must investigate. A missing .hmac file (e.g.,
// a pre-HMAC dump) skips
// verification and loads as before — only a present-but-mismatched HMAC
// is a failure, so rolling out the key never breaks existing deployments.
func (p *RedisPersistence) Load(ctx context.Context) error {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()

	fromDisk := false
	data, err := p.client.Get(ctx, snapshotKey).Bytes()
	if err == redis.Nil {
		if p.dumpPath == "" {
			// Fresh start, nothing to restore. Not a failure.
			p.recordLoadResult("success")
			return nil
		}
		data, err = os.ReadFile(p.dumpPath)
		if err != nil {
			if os.IsNotExist(err) {
				// Fresh start, no dump file. Not a failure.
				p.recordLoadResult("success")
				return nil
			}
			p.recordLoadResult("failure")
			return fmt.Errorf("read dump: %w", err)
		}
		fromDisk = true
	} else if err != nil {
		p.recordLoadResult("failure")
		return fmt.Errorf("redis get snapshot: %w", err)
	}
	payload, authenticated, err := p.unwrapSnapshot(data)
	if err != nil {
		p.recordLoadResult("failure")
		return fmt.Errorf("authenticate snapshot: %w", err)
	}
	if fromDisk && !authenticated {
		if err := p.verifyDumpHMAC(data); err != nil {
			p.recordLoadResult("failure")
			return err
		}
	}
	plaintext, err := p.decryptSnapshot(payload)
	if err != nil {
		p.recordLoadResult("failure")
		return fmt.Errorf("decode snapshot: %w", err)
	}
	var env Envelope
	if err := json.Unmarshal(plaintext, &env); err != nil {
		p.recordLoadResult("failure")
		return fmt.Errorf("unmarshal envelope: %w", err)
	}
	if err := p.coord.RestoreContext(ctx, &env); err != nil {
		p.recordLoadResult("failure")
		return fmt.Errorf("restore: %w", err)
	}
	if fromDisk {
		// Cache only a validated snapshot. Preserve the stored representation
		// so encrypted dumps never become plaintext Redis values after loading.
		if setErr := p.client.Set(ctx, snapshotKey, data, 0).Err(); setErr != nil {
			p.recordLoadResult("failure")
			return fmt.Errorf("redis set snapshot from dump: %w", setErr)
		}
	}
	p.recordLoadResult("success")
	return nil
}

// StartPeriodic launches a goroutine that calls Save on the given interval
// until the returned stop function is called. The goroutine exits cleanly
// when ctx is canceled. Stop is idempotent and safe to call multiple times.
// Stop cancels any in-flight Save and waits for it to return, so callers can safely
// call Save immediately after stop returns without racing on the dump file.
//
// Save errors from the periodic loop are logged via the standard log package
// (not the server logger — pkg/store is below the logger layer in the
// dependency graph). The metrics registry, if wired, records each failure
// under gonacos_snapshot_saves_total{result="failure"}. Operators alert on
// a non-zero failure rate.
func (p *RedisPersistence) StartPeriodic(ctx context.Context, interval time.Duration) (stop func()) {
	periodicCtx, cancel := context.WithCancel(ctx)
	ticker := time.NewTicker(interval)
	finished := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(finished)
		defer ticker.Stop()
		defer cancel()
		for {
			select {
			case <-periodicCtx.Done():
				return
			case <-ticker.C:
				if err := p.Save(periodicCtx); err != nil {
					if periodicCtx.Err() != nil && errors.Is(err, periodicCtx.Err()) {
						return
					}
					log.Printf("snapshot: periodic save failed: %v", err)
				}
			}
		}
	}()
	return func() {
		once.Do(func() {
			cancel()
			<-finished
		})
	}
}

// writeDumpFile writes data to path atomically: it writes to a sibling temp
// file then renames it into place. On POSIX systems rename is atomic, so a
// crash mid-write cannot leave a half-written dump file that would fail to
// load on next startup.
//
// The parent directory is created with mode 0o700 — the dump file contains
// bcrypt password hashes, namespace configs, and arbitrary config values
// (which may include database URLs with embedded credentials or API keys
// stored as Nacos configs). Restricting the directory to the gonacos
// process user is defense in depth: even if an attacker has shell access
// as another user on the host, they cannot traverse into the data
// directory to read the dump. MkdirAll only sets the mode on directories
// it creates; pre-existing directories keep whatever mode the operator
// set, so this is safe to call on a partially-provisioned data dir.
//
// The temp file is created by os.CreateTemp with mode 0o600 (Go's
// default), and os.Rename preserves the mode across the rename, so the
// final dump file is also 0o600 — only the gonacos user can read it.
func writeDumpFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	// POSIX requires syncing the directory to confirm the renamed entry.
	// Windows has different directory durability semantics; its runtime
	// recovery guarantees are not inferred from cross-compilation.
	if runtime.GOOS != "windows" {
		directory, err := os.Open(dir)
		if err != nil {
			return fmt.Errorf("open snapshot directory after replacement: %w", err)
		}
		err = directory.Sync()
		closeErr := directory.Close()
		if err != nil {
			return fmt.Errorf("sync snapshot directory after replacement: %w", err)
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

// hmacFilePath returns the path to the HMAC file paired with the dump at
// dumpPath. Kept as a function so the pairing convention is in one place:
// add ".hmac" to the dump path. (snapshot.json -> snapshot.json.hmac.)
func hmacFilePath(dumpPath string) string {
	return dumpPath + ".hmac"
}

// writeHMACFile supports legacy fixtures and migration tools. It computes the
// HMAC-SHA256 of data under key and writes the
// hex-encoded digest to a sibling .hmac file. The file is plain text (one
// line, no newline) so it's greppable and diff-friendly for operators
// inspecting rotation. Atomic write via writeDumpFile so a crash mid-write
// cannot leave a half-written HMAC that would fail verification on next
// Load.
//
// The HMAC is computed over the exact bytes that will be loaded — not the
// JSON envelope in memory — so a byte-level tamper (flipping a single bit
// in the dump file) is detected even if the resulting JSON is still valid.
func writeHMACFile(dumpPath string, key, data []byte) error {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	sum := mac.Sum(nil)
	encoded := make([]byte, hex.EncodedLen(len(sum)))
	hex.Encode(encoded, sum)
	return writeDumpFile(hmacFilePath(dumpPath), encoded)
}

// verifyDumpHMAC checks the dump against the sibling .hmac file. Three
// outcomes:
//
//   - No HMAC key configured: skip (nil). Old behavior — dumps load
//     without verification. The operator opted out.
//   - Key configured but no .hmac file: skip (nil). This is the rollout
//     window — pre-existing dumps without a tag remain readable; the next
//     Save writes an inline authenticated envelope. A missing
//     HMAC file is not a tamper signal; a present-but-wrong one is.
//   - Key configured and .hmac file present: compare. Mismatch returns
//     ErrSnapshotTampered. The dump is NOT loaded.
//
// hmac.Equal is used for the comparison (constant-time) so an attacker
// observing Load timing cannot leak the correct HMAC byte-by-byte via
// a comparison-side-channel.
func (p *RedisPersistence) verifyDumpHMAC(data []byte) error {
	if len(p.hmacKey) == 0 {
		return nil
	}
	expected, err := os.ReadFile(hmacFilePath(p.dumpPath))
	if err != nil {
		if os.IsNotExist(err) {
			// No .hmac file — skip verification. This is the
			// rollout window or an old dump.
			return nil
		}
		return fmt.Errorf("read dump hmac: %w", err)
	}
	mac := hmac.New(sha256.New, p.hmacKey)
	mac.Write(data)
	sum := mac.Sum(nil)
	encoded := make([]byte, hex.EncodedLen(len(sum)))
	hex.Encode(encoded, sum)
	if !hmac.Equal(expected, encoded) {
		return ErrSnapshotTampered
	}
	return nil
}

// rotateDumpFile copies prior backups from highest to lowest, then copies
// the current dump to .1. Every destination is replaced atomically, and the
// current dump remains present until Save replaces it with a new snapshot.
// An interrupted rotation can leave duplicate backup generations, but cannot
// turn an existing main snapshot into an apparent first startup.
func rotateDumpFile(path string, count int) error {
	if count <= 0 {
		return nil
	}
	current, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read current snapshot: %w", err)
	}
	for i := count; i > 1; i-- {
		src := fmt.Sprintf("%s.%d", path, i-1)
		dst := fmt.Sprintf("%s.%d", path, i)
		data, err := os.ReadFile(src)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read backup generation %d: %w", i-1, err)
		}
		if err := writeDumpFile(dst, data); err != nil {
			return fmt.Errorf("write backup generation %d: %w", i, err)
		}
	}
	if err := writeDumpFile(fmt.Sprintf("%s.1", path), current); err != nil {
		return fmt.Errorf("write backup generation 1: %w", err)
	}
	return nil
}
