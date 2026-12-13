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
| `GONACOS_REDIS_ADDR` | (unset) | Redis address for storage and multi-node sync. When set, the process uses the external Redis for independent Config/Auth records, full snapshots and Pub/Sub notifications. When unset, the process starts an embedded miniredis for in-process persistence with a disk-backed dump, and runs in standalone mode (no cross-node sync). |
| `GONACOS_ADMIN_PASSWORD` | (unset) | Chosen password for a new administrator; does not replace restored credentials. |
| `GONACOS_AUTH_SECRET` | random per process | Stable token signing key; share across cluster nodes. |
| `GONACOS_SNAPSHOT_ENCRYPTION_KEY` | (unset) | Standard Base64-encoded 32-byte AES-GCM snapshot key. |
| `GONACOS_DATA_DIR` | `<root>/.gonacos/data` | Directory for independent state files and the full snapshot (`snapshot.json`). Only used in standalone (embedded) mode. |
| `GONACOS_SNAPSHOT_INTERVAL` | `30s` | Interval for full snapshots; Config/Auth writes are committed separately. |
| `GONACOS_STATE_REFRESH_INTERVAL` | `1s` | Refresh committed configuration for missed notifications in Redis mode; negative disables background refresh. |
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
stored in the user registry and committed to the Auth state record. Bcrypt
includes a per-hash random salt and an adaptive work factor, so a leaked
snapshot does not yield to offline brute-force or rainbow-table attacks
the way a single-iteration hash would.

Snapshots written by earlier gonacos versions stored passwords as
single-iteration SHA-256 with a separate salt. These legacy hashes still
verify (the format is detected by the absence of the `bcrypt$` prefix),
and on the next successful login the user's password is transparently
re-hashed with bcrypt and the upgraded hash is committed before login succeeds. No password reset is required.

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

Multiple processes share committed Config and Auth records in Redis:

```sh
GONACOS_REDIS_ADDR=redis.internal:6379 gonacos serve :8848 --admin-password-file /etc/gonacos/admin-password --auth-secret-file /etc/gonacos/auth-secret
```

Use the same signing secret on every node; authenticated Redis mode rejects
startup without an explicit stable secret. Encryption and HMAC keys must also
match when enabled. Bootstrap creates the shared administrator once.
User, role and permission mutations are transactions against the latest
record. Configuration reads and authorization checks load committed state;
a completed revocation affects subsequent checks on other nodes. Requests
that already passed authorization are not retroactively cancelled.

Config updates use WATCH and MULTI/EXEC. Pub/Sub messages prompt a reload of
the committed record, so a delayed notification cannot reapply old content.
A periodic refresh (default 1s) recovers changes missed during disconnection.
Set `GONACOS_STATE_REFRESH_INTERVAL` or `WithStateRefreshInterval` to tune it;
a negative duration disables only this background loop. Request-time reads
still load the current record.

Naming continues to use asynchronous Pub/Sub and periodic snapshots.
This change does not add transactional persistence to Naming, Namespace or
AI registries. A snapshot of several services is also not a single
cross-service point-in-time transaction.

Member discovery registers each node with a 10s TTL and refreshes it every
3s. The node list, lookup and status APIs read the live provider; storage
failure returns a service error instead of a successful cached member list.

Redis commit acknowledgement does not replace Redis persistence and failover
configuration. A new node cannot infer revisions lost by a Redis rollback.
See the official [transaction](https://redis.io/docs/latest/develop/using-commands/transactions/),
[persistence](https://redis.io/docs/latest/operate/oss_and_stack/management/persistence/)
and [Pub/Sub](https://redis.io/docs/latest/develop/pubsub/) documentation for
the behavior of the underlying service.

### Persistence

Config and Auth mutations are confirmed before success is returned:

| Deployment | Independent records |
|---|---|
| Standalone | `<dataDir>/state/config.json`, `auth.json`, `manifest.json` |
| External Redis | `gonacos:state:config`, `gonacos:state:auth`, `gonacos:state:manifest` |

Each record includes a logical name, revision and checksum. Optional
AES-256-GCM and HMAC settings apply to these records as well as snapshots.
Files are written under a cross-process lock using a temporary file,
file sync, atomic replacement and directory sync. Redis updates retry only
confirmed WATCH conflicts. A lost commit acknowledgement returns
`ErrStateCommitUncertain`; read the state before retrying a mutation.

Records missing after migration, invalid authentication tags, corrupt data
and observed revision regressions are errors. HTTP returns 503 for state
storage failures; gRPC returns a service error. Authorization does not use
stale cached permissions during an outage. Readiness checks include both
Auth and Config records, in addition to Redis connectivity.

The full `gonacos:snapshot` record is still saved periodically (default 30s)
and during graceful shutdown. Standalone mode also saves `snapshot.json`.
This remains the persistence mechanism for other services and an input for
first-time migration. Once independent Config/Auth records exist, a legacy
snapshot cannot overwrite them during startup.

New HMAC-protected snapshots carry the tag and payload in one envelope.
Encrypted payloads use AES-256-GCM with a random nonce. Legacy plaintext,
encrypted and sidecar-HMAC snapshots remain readable for migration.
When rotation is enabled, backups are `snapshot.json.1`,
`snapshot.json.2`, and so on. The old main file stays present until its
atomic replacement; rotation does not remove it first.

For standalone offline recovery, stop the server and back up the entire
data directory plus separately protected keys. In external Redis mode,
back up the Redis dataset (including all three `gonacos:state:*` records and
`gonacos:snapshot`) plus the keys; the local data directory is not used for
these records. Copying only `snapshot.json` can omit the latest committed
Config/Auth changes. For online backup, use
`GET /v3/admin/ops/backup`: it reads current service state and fails if any
service cannot be captured. The export is unencrypted JSON containing
configuration values and password hashes; protect its transport and storage.

Each service currently serializes its full JSON state per transaction.
Measure the expected configuration count and write rate before selecting
this implementation for large or write-heavy installations. Linux process
termination tests do not establish device power-loss guarantees. Windows
runtime durability requires separate validation.

### Health checks

| Endpoint | Purpose |
|----------|---------|
| `GET /v3/console/health/liveness` | Process is alive (always 200 once started) |
| `GET /v3/console/health/readiness` | Redis connectivity and readable Config/Auth state |
| `GET /v3/admin/core/state/liveness` | Admin liveness |
| `GET /v3/admin/core/state/readiness` | Admin readiness (Redis and Config/Auth state) |

Configure load balancer health checks against `/v3/console/health/readiness`.
The readiness probe checks Redis plus the Config/Auth records with a 2s
timeout and returns:

- `200 OK` when Redis and the Config/Auth records are readable.
- `503 Service Unavailable` when Redis or either state record is unavailable —
  load balancers should stop sending traffic to that node.

Liveness (`/liveness`) returns 200 as long as the process is alive,
regardless of dependency state. Use liveness for kubelet's "restart the pod"
probe and readiness for the load balancer's "route traffic here" probe.

## Backup and restore

Backups capture current service state in a single JSON envelope. Each service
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

Restore replaces state only for services included in `env.Services`. Omitted
services remain unchanged. Config/Auth restoration commits new durable
revisions; see the transaction and identity details below.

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

Restore validates every included service before modifying state. Config/Auth
restore operations each commit a new revision. The complete restore is not
a single cross-service transaction: a later commit failure can leave earlier
services restored. Inspect the response and actual state before retrying.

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
  Redis member keys through the current member provider, so backup members are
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

### First upgrade to independent state records

Before moving from periodic-snapshot-only versions:

1. Export an authenticated backup and preserve the original data and keys.
2. Stop every old node before starting any new node against the same Redis.
3. Start one new node. It imports legacy Config/Auth data only when the
   independent records have not yet been created, then records the migration
   manifest.
4. Check readiness and the expected users, permissions and configurations.
5. Start the remaining new nodes with the same signing/encryption/HMAC keys.

After migration, a missing independent record is a recovery error. Do not
delete the manifest or replace records with an old snapshot to force startup.
An intentional restore must go through the restore API and commits a new
revision. Older binaries do not read these state records or the new inline
HMAC envelope; reverting requires the pre-upgrade binary, backup and keys.

### Rolling upgrade with the same state format

Once all nodes support independent records, drain one node, stop it, replace
the binary and start it again. Restore traffic only after readiness succeeds,
then repeat for the next node. A restarted node loads Config/Auth directly
from the shared records, including changes made while it was down.

Naming and other services retain their existing snapshot and notification
behavior. Do not describe their recovery as equivalent to Config/Auth
transactions. In standalone mode, preserve the whole data directory across
the stop/start cycle.

### Version compatibility

The backup envelope carries a `version` field (`gonacos/v1`). Future
releases that change the schema will bump this version. Restore rejects
envelopes with a missing version; operators should inspect the field before
restoring backups from unknown sources.
