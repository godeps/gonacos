# Operations Guide

This guide covers configuration, deployment, backup/restore, observability,
and upgrade procedures for GoNacos. It targets operators running the server
in production and development.

## Configuration

GoNacos is configured through command-line flags and environment variables.
There is no external config file; the server is intentionally minimal so the
common CLI options are visible in `gonacos serve --help`; additional embedding
and environment options are listed in the README.

### Startup modes

```
gonacos version                # print build version
gonacos serve [flags] [addr]   # start authenticated HTTP + gRPC servers
gonacos config get|publish|delete [flags]
gonacos run [flags] -- command [arguments...]
```

The default HTTP listen address is `:8848`. The gRPC server follows the
Nacos convention of HTTP port + 1000 (e.g. `8848` → `9848`).

The CLI requires an administrator password on a fresh data directory and
refuses to start after a snapshot restore error. See
[Application configuration](application-config.md) for credential files,
scoped application accounts, snapshot encryption, and migration details.
The library default remains compatible unless `WithAuthRequired(true)` is set.

### Environment variables

| Variable | Default | Purpose |
|----------|---------|---------|
| `GONACOS_ADDR` | `:8848` | Makefile listen address; the binary uses its positional address |
| `GONACOS_LOG_LEVEL` | `INFO` | Process log level (case-insensitive: `DEBUG`, `INFO`, `WARN`, `ERROR`; unknown values default to `INFO`). `WARN` suppresses INFO lines; `ERROR` suppresses both INFO and WARN. Only affects the default stderr logger; a custom logger passed via `WithLogger` is responsible for its own filtering. |
| `GONACOS_REDIS_ADDR` | (unset) | Redis address for storage and multi-node sync. When set, the process uses the external Redis for both snapshot persistence (key `gonacos:snapshot`) and pub/sub sync. When unset, the process starts an embedded miniredis for in-process persistence with a disk-backed dump, and runs in standalone mode (no cross-node sync). |
| `GONACOS_ADMIN_PASSWORD` | (unset) | Chosen password for a new administrator; does not replace restored credentials. |
| `GONACOS_AUTH_SECRET` | random per process | Stable token signing key; share across cluster nodes. |
| `GONACOS_SNAPSHOT_ENCRYPTION_KEY` | (unset) | Standard Base64-encoded 32-byte AES-GCM snapshot key. |
| `GONACOS_DATA_DIR` | `<root>/.gonacos/data` | Directory for the embedded Redis disk dump (`snapshot.json`). Only used in standalone (embedded) mode. |
| `GONACOS_SNAPSHOT_INTERVAL` | `30s` | Interval for periodic snapshot saves. Go duration syntax (e.g. `10s`, `2m`). |
| `GONACOS_HTTP_RATE_RPS` | `0` (disabled) | Per-client-IP HTTP rate limit in requests per second. Burst defaults to 2x rps. Recommended production: `100`. |
| `GONACOS_HTTP_MAX_BODY` | `10485760` (10 MiB) | Maximum HTTP request body size in bytes. `-1` disables the cap. |
| `GONACOS_HTTP_WRITE_TIMEOUT` | `30s` | Maximum HTTP response write duration. `-1` disables. |
| `GONACOS_HTTP_IDLE_TIMEOUT` | `120s` | Maximum idle keep-alive duration. `-1` disables. |

### Resource limits

The in-memory store has no built-in quotas beyond the namespace quota (200
configs per namespace by default). HTTP-level limits protect against abuse:

- **Request body cap** (`GONACOS_HTTP_MAX_BODY`, default 10 MiB): oversized
  POST/PUT bodies return 413 instead of OOMing the server.
- **Per-IP rate limit** (`GONACOS_HTTP_RATE_RPS`, default disabled): token
  bucket per client IP, honored with burst = 2x rps. Exceeding the limit
  returns 429 (HTTP) or RESOURCE_EXHAUSTED (gRPC status 8) with a
  `Retry-After` header. The same limiter covers both protocols, so a single
  client IP shares one bucket across HTTP and gRPC — an SDK client cannot
  bypass its HTTP quota by switching protocols.
- **HTTP timeouts**: `ReadHeaderTimeout` 5s, `WriteTimeout`
  (`GONACOS_HTTP_WRITE_TIMEOUT`, default 30s), `IdleTimeout`
  (`GONACOS_HTTP_IDLE_TIMEOUT`, default 120s). The gRPC HTTP/2 server
  also enforces `ReadHeaderTimeout` 5s (slowloris protection) and
  `IdleTimeout` 5m.
- **Shutdown timeout** (`GONACOS_SHUTDOWN_TIMEOUT`, default 30s): the
  maximum time `Shutdown` waits for in-flight HTTP/gRPC handlers to
  complete before forcibly closing connections. Prevents a stuck handler
  from blocking a rolling restart indefinitely. Set to `-1` to wait
  forever (not recommended in production).
- **gRPC frame size cap** (`GONACOS_GRPC_MAX_FRAME_BYTES`, default 4 MiB):
  the maximum payload size of a single gRPC frame the server accepts. A
  peer declaring a larger frame is rejected with `RESOURCE_EXHAUSTED`
  (gRPC status 8) before any body allocation, so a malicious client
  cannot drive the process into OOM by claiming a 4 GiB body. Set to
  `-1` to disable the cap (not recommended in production).
- **Connection cap** (`GONACOS_MAX_CONNS`, default 10000): maximum
  concurrent TCP connections across HTTP + gRPC. When the cap is reached,
  new connections are immediately closed (the peer sees a reset) rather
  than queued — queuing would still hold the file descriptor, defeating
  the cap. Pair with the per-IP rate limiter for request-level protection.
  Set to `-1` to disable (not recommended in production).

Operators running in production should monitor memory via the `/metrics`
endpoint and restart the process if heap usage approaches the cgroup limit.

## Security hardening

### Security response headers

Every HTTP response carries standard security headers that protect the
embedded React console and the JSON API from common client-side attacks:

| Header | Value | Purpose |
|--------|-------|---------|
| `X-Content-Type-Options` | `nosniff` | Blocks MIME sniffing |
| `X-Frame-Options` | `SAMEORIGIN` | Clickjacking protection |
| `Referrer-Policy` | `strict-origin-when-cross-origin` | Limits referrer leakage |
| `X-XSS-Protection` | `0` | Disables buggy legacy XSS auditor |
| `Strict-Transport-Security` | `max-age=31536000; includeSubDomains` | HSTS (only under TLS) |

Headers are set by the outermost middleware so they appear on every
response — including 429s from rate limiting, 413s from body caps, 500s
from panic recovery, and 404s from the catch-all. Inner handlers can
override any header per-route.

### Login brute-force protection

The `/v3/auth/user/login` and `/v1/auth/users/login` endpoints share a
per-(client-IP, username) lockout policy. After `maxFailures` consecutive
failed logins within `failWindow`, the pair is locked for `lockoutDuration`; a successful
login resets the counter. Recommended production: 5 failures, 5m window,
15m lockout.

When embedding, use `WithLoginThrottle(maxFailures, failWindow, lockoutDuration)`.
For the CLI, set the environment variables before starting the process:

```bash
export GONACOS_LOGIN_MAX_FAILURES=5
export GONACOS_LOGIN_FAIL_WINDOW=5m
export GONACOS_LOGIN_LOCKOUT_DURATION=15m
gonacos serve :8848 --admin-password-file /etc/gonacos/admin-password --auth-secret-file /etc/gonacos/auth-secret
```

There are no login-throttle CLI flags. Throttling is disabled unless
`GONACOS_LOGIN_MAX_FAILURES` is positive; the default window and lockout
are 5m and 15m once enabled.

A locked pair receives `429 Too Many Requests` with a `Retry-After` header
without calling the login handler, so an attacker cannot probe passwords
even if the underlying auth service is slow.

### Password storage

User passwords are hashed with bcrypt (cost 12 by default) before being
stored in the in-memory user registry and persisted to snapshots. Bcrypt
includes a per-hash random salt and an adaptive work factor, so a leaked
snapshot does not yield to offline brute-force or rainbow-table attacks
the way a single-iteration hash would.

Snapshots written by earlier gonacos versions stored passwords as
single-iteration SHA-256 with a separate salt. These legacy hashes still
verify (the format is detected by the absence of the `bcrypt$` prefix),
and on the next successful login the user's password is transparently
re-hashed with bcrypt and the upgraded hash is persisted on the next
snapshot save. No password reset is required.

The bcrypt cost is tunable via the `GONACOS_BCRYPT_COST` env var for
testing or hardware tuning; valid range is 4 (bcrypt minimum) to 31
(bcrypt maximum). Values outside the range are ignored and the default
(12) is used. Lower the cost only for test suites — production should
keep 12 or higher.

### Request tracing

Every response carries an `X-Request-Id` header (e.g.
`gonacos-1m0abc23-000042`). The ID is generated from an atomic counter +
process start time (no crypto dependency on the hot path) and is logged
in the access log line, so an operator receiving a report can correlate
a specific response to its log entry by the request ID.

IDs are scoped to the process and reset on restart — they are not
globally unique, but they are unique within a single process lifetime
and stable enough for log correlation.

### Panic recovery

Both HTTP and gRPC handlers are wrapped with a deferred `recover()`. A
panicking handler produces a structured 500 response (HTTP) or gRPC
INTERNAL status (code 13) carrying the request ID, plus a single log
line with the stack trace. The server stays up — the panic does not
crash the process or tear down the connection.

Without recovery, Go's `net/http` recovers the panic but writes no
response, so the client sees a connection reset and the operator has no
log line tying the failure to a request.

## Deployment

### Single process (standalone)

The default deployment is a single process with in-memory state. This is the
mode implemented by `cluster.Mode = "standalone"`. It is appropriate for
development, CI, and small production workloads that can tolerate a restart
on failure.

```
gonacos serve :8848 --admin-password-file /etc/gonacos/admin-password --auth-secret-file /etc/gonacos/auth-secret
```

### Multi-node (Redis sync)

For application configuration with shared account and permission management,
use a single instance. Redis sync propagates Config and Naming events only:
nodes publish those writes through Redis pub/sub and apply remote events via
idempotent `ApplyRemote*` methods. Users, password changes, roles, and
permissions are not propagated to other running nodes.

Multiple processes can share one Redis for Config/Naming event propagation:

```
GONACOS_REDIS_ADDR=redis.internal:6379 gonacos serve :8848 --admin-password-file /etc/gonacos/admin-password --auth-secret-file /etc/gonacos/auth-secret
```

All nodes accept configuration and naming reads and writes. Those writes
are applied locally and then published asynchronously to peers. Revoking a
user or permission on one node does not revoke access or stop notifications
on the other nodes.

Initialize nodes from the same identity snapshot and reuse the same signing
secret. Independently creating the same username and password can produce
different bcrypt hashes, so matching passwords alone do not make tokens
portable between nodes. Each node also saves its local state to the shared
`gonacos:snapshot` key; a running node with old identity data can overwrite a
newer identity snapshot. For identity changes, stop all related nodes,
update the common identity snapshot, and restart every node from that state.

Member discovery is automatic: each node registers itself in Redis with a
10s TTL refreshed by a 3s heartbeat. `GET /v3/admin/core/cluster/node/list`
returns all live members. A node that stops heartbeating is dropped from
the list after the TTL expires.

This mode provides **eventual consistency**, not linearizability. Two
nodes writing to the same config key simultaneously will both apply locally
and publish; the last pub/sub event to arrive on each node wins. For
strong consistency, run a single gonacos process per shard.

### Persistence

State is persisted to Redis on a 30s ticker and on graceful shutdown under
the `gonacos:snapshot` key. Without snapshot encryption, the stored value is
the JSON envelope returned by the HTTP backup endpoint. With a snapshot
encryption key configured, the value is a versioned AES-256-GCM envelope
containing a random nonce and ciphertext. Standalone disk dumps use the same
stored bytes as Redis.

HTTP backup exports remain unencrypted JSON, including configuration values
and password hashes. Enabling snapshot encryption does not rewrite existing
plaintext backups or encrypt Redis pub/sub events. Keep exports and their
storage private; see [Application configuration](application-config.md) for
key configuration and migration.

- **Standalone mode** (no `GONACOS_REDIS_ADDR`): an embedded miniredis runs
  in-process. The envelope is also mirrored to
  `<GONACOS_DATA_DIR>/snapshot.json` so state survives process restarts.
  Killing the process ungracefully may lose up to 30s of writes (the periodic
  tick window). Send `SIGINT` or `SIGTERM` for a clean shutdown that flushes
  the final snapshot.
- **Redis sync mode** (`GONACOS_REDIS_ADDR` set): the snapshot is stored in
  the shared external Redis. Durability depends on the Redis instance's own
  persistence configuration (RDB/AOF). Each node loads the currently stored
  snapshot on startup; pub/sub does not refresh its identity state.

**Atomic writes**: the disk dump is written via a temp-file-then-rename
pattern, so a crash mid-write cannot leave a half-written dump file that
would fail to load on next startup. The dump file is either the previous
snapshot or the new one — never a partial write.

**Backup rotation**: when `WithSnapshotBackupCount(n)` is set (n > 0), each
save shifts the existing dump file to `snapshot.1.json`, `snapshot.1.json`
to `snapshot.2.json`, ..., dropping the oldest when the count is exceeded.
This protects against a corrupted latest snapshot — the operator can
manually promote `snapshot.1.json` to `snapshot.json` and restart. Recommended
production value: 5.

The administrator-only HTTP backup endpoint (`GET /v3/admin/ops/backup`)
provides an on-demand, unencrypted JSON snapshot for disaster recovery or
migration.

### Health checks

| Endpoint | Purpose |
|----------|---------|
| `GET /v3/console/health/liveness` | Process is alive (always 200 once started) |
| `GET /v3/console/health/readiness` | Process is ready to serve traffic (pings Redis) |
| `GET /v3/admin/core/state/liveness` | Admin liveness |
| `GET /v3/admin/core/state/readiness` | Admin readiness (pings Redis) |

Configure load balancer health checks against `/v3/console/health/readiness`.
The readiness probe pings the Redis client (external or embedded) with a 2s
timeout and returns:

- `200 OK` when Redis is reachable — the node can persist state and accept writes.
- `503 Service Unavailable` when Redis is unreachable — load balancers should
  stop sending traffic to a node that can't persist state.

Liveness (`/liveness`) returns 200 as long as the process is alive,
regardless of dependency state. Use liveness for kubelet's "restart the pod"
probe and readiness for the load balancer's "route traffic here" probe.

## Backup and restore

Backups capture all in-memory state as a single JSON envelope. Each service
(namespace, config, naming, auth, ai, cluster) implements its own
snapshot/restore; the coordinator stitches them together.

### Backup

Backup and restore require a current administrator login token. The Bash
examples below use `curl`, `jq`, the initialized `nacos` administrator, and
its single-line password file. Define this helper once in the current shell;
it obtains a new token on each call. Use a protected HTTPS URL for remote
access.

```bash
set -euo pipefail
umask 077
GONACOS_SERVER=http://127.0.0.1:8848

gonacos_admin_token() {
  tr -d '\r\n' < /etc/gonacos/admin-password |
    curl -fsS \
      --data-urlencode 'username=nacos' \
      --data-urlencode 'password@-' \
      "$GONACOS_SERVER/v3/auth/user/login" |
    jq -er '.data.accessToken | select(type == "string" and length > 0)'
}

gonacos_token="$(gonacos_admin_token)"
curl -fsS -H "Authorization: Bearer $gonacos_token" \
  "$GONACOS_SERVER/v3/admin/ops/backup" \
  -o "gonacos-$(date +%Y%m%d).json"
unset gonacos_token
```

The response is a JSON document with this top-level shape:

```json
{
  "version": "gonacos/v1",
  "created_at": "2026-06-25T12:00:00Z",
  "services": {
    "namespace": [...],
    "config": {...},
    "naming": [...],
    "auth": {...},
    "ai": {...},
    "cluster": {...}
  }
}
```

### Restore

Use the login helper above to authenticate against the current instance:

```bash
gonacos_token="$(gonacos_admin_token)"
curl -fsS -X POST -H "Authorization: Bearer $gonacos_token" \
  -H "Content-Type: application/json" \
  --data-binary @gonacos-20260625.json \
  "$GONACOS_SERVER/v3/admin/ops/restore"
unset gonacos_token
```

Restore replaces the current in-memory state wholesale. Any state present
before the restore that is not in the backup envelope is discarded.

### Scheduled backup

Place the login and backup commands in an operator-managed script such as
`/usr/local/sbin/gonacos-backup`. The script should set its own server URL,
read the administrator password file, obtain a fresh token for every run,
and stop if login or backup fails. Save to a temporary file with private
permissions, rename it after a successful download, and apply retention only
to completed backup files. Keep the token in memory for that run.

Once that script is installed, schedule it with cron:

```cron
0 2 * * * /usr/local/sbin/gonacos-backup
```

### Restore semantics

- **Auth tokens and identity state**: with a stable signing secret, an
  unexpired token can remain valid after restart or restore when its
  credential fingerprint matches the restored password hash and the user
  remains enabled. Authorization uses the current user, role bindings, and
  permissions. Changing the signing secret invalidates existing signatures;
  old-format tokens without a credential fingerprint require a new login.
  Restore replaces the current users, passwords, roles, and permissions
  with the backup's identity state. Restoring an older identity backup can
  restore previously removed access and make unexpired tokens matching those
  old credentials valid again when the signing secret is unchanged.
- **Naming ephemeral instances**: the last heartbeat timestamp is preserved.
  The lease tracker re-evaluates expiry against the current clock, so
  instances that have been silent for longer than the TTL are marked
  unhealthy immediately after restore.
- **Cluster self member**: the running process's self identity is always
  preserved over the backup's self entry. Other members from the backup are
  merged in. In Redis sync mode, live member discovery happens via the
  Redis hash on the next `ListMembers()` call, so backup members are
  metadata only.

## Observability

### Metrics

`GET /metrics` returns Prometheus text exposition format on the standard
scrape path (no `/nacos` prefix), so the default `prometheus.yml`
`metrics_path: /metrics` works without configuration. When
`GONACOS_METRICS_TOKEN` or `WithMetricsToken` is set, scrapers must send that
value as a Bearer token; otherwise `/metrics` is public. The mirror at
`GET /v3/admin/ops/metrics` always requires a valid administrator login token,
including when the CLI uses `--allow-anonymous`. It uses ordinary administrator
authentication independently of the `/metrics` scrape token.

The following metrics are always present:

| Metric | Type | Purpose |
|--------|------|---------|
| `process_goroutines` | gauge | Live goroutine count |
| `process_heap_alloc_bytes` | gauge | Go heap allocation |
| `process_gc_count` | gauge | Completed GC cycles |
| `process_start_time_seconds` | gauge | Process start epoch |
| `gonacos_http_requests_total{method,status}` | counter | HTTP requests served, by method and status code |
| `gonacos_http_request_duration_seconds{method}` | histogram | HTTP request latency in milliseconds (buckets: 1, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000) |
| `gonacos_grpc_requests_total{method,status}` | counter | gRPC requests served, by gRPC path and status code |
| `gonacos_grpc_request_duration_seconds{method}` | histogram | gRPC request latency in milliseconds (same buckets as HTTP) |
| `gonacos_namespaces_total` | gauge | Number of namespaces |
| `gonacos_configs_total` | gauge | Total config items across all namespaces |
| `gonacos_services_total` | gauge | Total registered services across all namespaces |
| `gonacos_instances_total` | gauge | Total service instances across all services |
| `gonacos_users_total` | gauge | Number of registered users |
| `gonacos_grpc_connections` | gauge | Active long-lived gRPC push connections (SDK clients subscribed to config/service changes) |
| `gonacos_push_total{type="config"}` | counter | Config change notifications pushed to subscribers |
| `gonacos_push_total{type="service"}` | counter | Service change notifications pushed to subscribers |
| `gonacos_config_subscriptions` | gauge | Active config subscriptions (client × dataId) |
| `gonacos_service_subscriptions` | gauge | Active service subscriptions (client × serviceName) |

Scrape this endpoint from Prometheus:

```yaml
scrape_configs:
  - job_name: gonacos
    static_configs:
      - targets: ["localhost:8848"]
    # metrics_path defaults to /metrics — no override needed.
```

### Access log

Each HTTP request is logged at INFO level with method, path, status, bytes,
duration, remote address, and request ID. Health and metrics probes are
excluded by default to keep the signal-to-noise ratio high. Set
`GONACOS_HTTP_VERBOSE_LOG=1` or pass `WithHTTPVerboseLog(true)` to log
every request including probes.

Each gRPC request is logged similarly: `grpc <method> <path> status=<code>
duration=<dur> remote=<addr>`. Unary RPCs log when the response is sent;
streaming RPCs log when the stream closes (one line per connection, not
per frame). The gRPC access log uses the same logger as the HTTP access
log, so a single log stream covers both protocols.

### Process info

`GET /v3/admin/ops/info` returns a JSON snapshot of the process: version,
goroutine count, heap stats, GC count, and current time.

### Profiling

Go pprof endpoints are mounted under `/v3/admin/ops/pprof/`:

| Path | Purpose |
|------|---------|
| `/v3/admin/ops/pprof/` | Index of available profiles |
| `/v3/admin/ops/pprof/heap` | Heap profile |
| `/v3/admin/ops/pprof/goroutine` | Goroutine profile |
| `/v3/admin/ops/pprof/profile` | CPU profile (30s default) |
| `/v3/admin/ops/pprof/trace` | Execution trace |

Capture a CPU profile:

```
go tool pprof http://localhost:8848/v3/admin/ops/pprof/profile?seconds=60
```

## Upgrade

### In-place upgrade with backup

1. Back up the current state using the login helper from the Backup section:
   ```bash
   gonacos_token="$(gonacos_admin_token)"
   curl -fsS -H "Authorization: Bearer $gonacos_token" \
     "$GONACOS_SERVER/v3/admin/ops/backup" -o pre-upgrade.json
   unset gonacos_token
   ```
2. Stop the old process.
3. Replace the binary.
4. Start the new process.
5. If a manual restore is needed, obtain a fresh token from the restarted
   instance before restoring:
   ```bash
   gonacos_token="$(gonacos_admin_token)"
   curl -fsS -X POST -H "Authorization: Bearer $gonacos_token" \
     -H "Content-Type: application/json" \
     --data-binary @pre-upgrade.json \
     "$GONACOS_SERVER/v3/admin/ops/restore"
   unset gonacos_token
   ```

### Rolling upgrade (Redis sync mode)

In Redis sync mode, Config/Naming changes continue to propagate while
individual nodes are upgraded. Identity state is not refreshed by pub/sub;
keep it unchanged during a rolling upgrade and follow the coordinated
procedure above when changing users or permissions. To upgrade:

1. Drain traffic from one node (e.g. mark it unhealthy in the load
   balancer).
2. Stop the node.
3. Replace the binary.
4. Start the new node — it rejoins the Redis sync group, picks up
   subsequent pub/sub events, and serves traffic.
5. Repeat for each node.

For full state recovery (e.g. existing configs that are not subsequently
modified), restore from a backup on the new node before joining the sync
group. There is no leader election, so any node can be upgraded first.

In standalone mode, state is persisted to the embedded Redis disk dump on
shutdown and restored on startup, so a simple stop-binary-start cycle
preserves state. The in-place backup procedure above is still recommended
for extra safety before upgrades.

### Version compatibility

The backup envelope carries a `version` field (`gonacos/v1`). Future
releases that change the schema will bump this version. Restore rejects
envelopes with a missing version; operators should inspect the field before
restoring backups from unknown sources.
