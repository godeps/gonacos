# GoNacos

[English](README.md) | [中文](README.zh-CN.md)

GoNacos is a Go configuration and service-discovery server targeting the
Nacos v3 HTTP and gRPC protocols. It supports the official
`nacos-group/nacos-sdk-go/v2` client. Run it as a binary or embed it in
another Go program; see Compatibility below for the supported scope.

## Features

- **v3 wire compatible**: HTTP (`/v3/admin`, `/v3/console`, `/v3/client`, `/v3/auth`)
  and gRPC (`Request`, `RequestStream`, `BiRequestStream`) surfaces matching
  Nacos v3.2.2.
- **Configuration service**: publish/query/delete/list, batch listen, history,
  clone, import/export, beta/gray releases.
- **Naming service**: instance register/deregister, service list/discover,
  subscriber push, health checks, ephemeral leases.
- **Auth**: users, roles, permissions, HMAC token login, RBAC authorization.
- **Namespace**: CRUD with the default `public` namespace seeded.
- **Cluster**: standalone (embedded miniredis) or Redis-backed multi-node sync
  via pub/sub.
- **AI registry**: prompts, skills, agent specs, MCP servers, A2A agents
  (Nacos AI extension).
- **Application access**: independent `pkg/client`, `gonacos config` commands,
  and `gonacos run` startup environment injection.
- **Persistence**: transactional Config/Auth state in files or shared Redis;
  all-service snapshots for export, migration and the remaining services.
- **Embeddable**: import `github.com/godeps/gonacos/pkg/server` and run a
  Nacos-compatible service inside your own process.

## Install

As a library:

```sh
go get github.com/godeps/gonacos@latest
```

As a binary:

```sh
git clone https://github.com/godeps/gonacos
cd gonacos
make build
```

## Quick start (server binary)

The server CLI requires authenticated business requests by default. Set your
administrator password on the first start. Existing snapshots keep their own
administrator credentials. The login name is `nacos`.

```bash
make build
read -r -s -p 'Administrator password: ' GONACOS_ADMIN_PASSWORD
printf '\n'
export GONACOS_ADMIN_PASSWORD
./gonacos serve 127.0.0.1:8848
```

The console is at `http://127.0.0.1:8848/v3/console/ui`; health probes remain
public. For repeatable deployments, use credential files and stable signing
and snapshot keys as described in [Application configuration](docs/application-config.md).

From another terminal, using a password file containing your chosen password:

```bash
export GONACOS_SERVER=http://127.0.0.1:8848
export GONACOS_USERNAME=nacos
./gonacos config publish --data-id app.env --file ./app.env \
  --password-file /path/to/gonacos.password
./gonacos run --data-id app.env --format dotenv \
  --password-file /path/to/gonacos.password -- ./your-app
```

`run` validates configuration before starting the child process, injects
variables without shell evaluation, and preserves the application's exit code.
Changes to remote configuration require a restart of this process; use the
upstream SDK's listener API for live updates. `--allow-anonymous` is an explicit
local-development option. The embedding API keeps its previous default unless
`WithAuthRequired(true)` is selected.

Configuration and identity writes commit before success is returned. Shared
Redis nodes check current permissions on each authorization decision; a storage
outage returns a service error. See [storage and migration](docs/application-config.md#存储与恢复)
for independent records, required shared keys, backup procedures and limits.

## Embed in your program

Import `github.com/godeps/gonacos/pkg/server` and construct a `*server.Server`:

```go
package main

import (
    "context"
    "log"
    "os"
    "os/signal"

    "github.com/godeps/gonacos/pkg/config"
    "github.com/godeps/gonacos/pkg/server"
)

func main() {
    ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
    defer stop()
    srv, err := server.New(
        server.WithAddr("127.0.0.1:8848"),
        server.WithRoot("."),
        server.WithAuthRequired(true),
        server.WithAdminPassword(os.Getenv("GONACOS_ADMIN_PASSWORD")),
        server.WithStrictSnapshot(true),
    )
    if err != nil { log.Fatal(err) }
    // Direct service access is trusted in-process code.
    err = srv.Services().Config.Publish(config.PublishRequest{
        NamespaceID: "public", GroupName: "DEFAULT_GROUP",
        DataID: "app.yml", Content: "log_level: info", Type: "yaml",
    })
    if err != nil { log.Fatal(err) }
    // Start blocks until cancellation and saves state during shutdown.
    if err := srv.Start(ctx); err != nil { log.Fatal(err) }
}
```

## Configuration

Options (`server.With*`):

| Option | Default | Description |
|---|---|---|
| `WithAddr(addr)` | `:8848` | HTTP listen address. Use `:0` to let the kernel pick a free port; `HTTPAddr()` reports the bound port. |
| `WithGRPCAddr(addr)` | derived (`HTTP+1000`) | gRPC listen address. Use `:0` to let the kernel pick a free port; `GRPCAddr()` reports the bound port. |
| `WithRedisAddr(addr)` | `""` (embedded) | Redis address. Empty = embedded miniredis (standalone). Non-empty = external Redis + cluster sync. |
| `WithDataDir(dir)` | `<root>/.gonacos/data` | Directory for standalone state files and snapshots. Ignored when `WithRedisAddr` is set. |
| `WithSnapshotInterval(d)` | `30s` | Periodic full-snapshot interval; Config/Auth writes commit separately. |
| `WithStateRefreshInterval(d)` | `1s` | Recover missed Config notifications in Redis mode; negative disables background refresh. |
| `WithRoot(root)` | `.` | Project root for OpenAPI contract enumeration (501 stubs for unimplemented endpoints). |
| `WithAuthRequired(bool)` | embedding `false`; CLI `true` | Authenticate HTTP/gRPC business requests and authorize individual configurations by resource. |
| `WithAdminPassword(password)` | unset | Initial administrator password; required for a new auth-required instance. |
| `WithSnapshotEncryptionKey(key)` | unset | Raw 32-byte AES-GCM key for state records and snapshots. |
| `WithAuthSecret(secret)` | random per-process | HMAC-SHA256 token signing secret. **Set this** when running multiple nodes that must verify each other's tokens. |
| `WithTLS(certFile, keyFile)` | `""` (plaintext) | PEM-encoded cert + key for TLS on both HTTP and gRPC. gRPC negotiates HTTP/2 via ALPN. |
| `WithLogger(l)` | stderr via `log` | Plug in a structured logger (zap, zerolog, slog) by wrapping it to match the `Logger` interface. Custom loggers are responsible for their own level filtering; use `WithLogLevel` for the default stderr logger. |
| `WithLogLevel(level)` | `INFO` | Minimum log level the default stderr logger emits. `WARN` suppresses INFO lines; `ERROR` suppresses both INFO and WARN. Only affects the default logger — a custom `WithLogger` is untouched. |
| `WithStrictSnapshot(bool)` | `false` | When `true`, `New` returns an error if the snapshot fails to load instead of starting with empty state. |
| `WithHTTPRateLimit(rps, burst)` | `0` (disabled) | Per-client-IP token bucket rate limit on HTTP. Honors `X-Forwarded-For` for layer-7 proxy deployments. Recommended production: `100, 200`. |
| `WithHTTPMaxBody(bytes)` | `10485760` (10 MiB) | Maximum HTTP request body size. Oversized bodies return 413. Pass `-1` to disable (not recommended). |
| `WithHTTPWriteTimeout(d)` | `30s` | Maximum HTTP response write duration. Pass `-1` to disable. |
| `WithHTTPIdleTimeout(d)` | `120s` | Maximum idle (keep-alive) duration for HTTP connections. Pass `-1` to disable. |
| `WithHTTPVerboseLog(bool)` | `false` | When `true`, log every HTTP request including health/metrics probes. When `false`, noisy paths are excluded. |
| `WithLoginThrottle(maxFailures, failWindow, lockoutDuration)` | `0` (disabled) | Per-(client-IP, username) brute-force lockout on `/v3/auth/user/login`. Recommended production: `5, 5m, 15m`. |
| `WithSnapshotBackupCount(n)` | `0` (disabled) | Retain the prior N disk-dump snapshots as `snapshot.json.1`, `snapshot.json.2`, ... so a corrupted latest snapshot can be recovered. Recommended: `5`. |
| `WithShutdownTimeout(d)` | `30s` | Maximum time Shutdown waits for in-flight handlers to complete before forcibly closing connections. Pass `-1` to wait forever (not recommended). |
| `WithGRPCMaxFrameBytes(n)` | `4194304` (4 MiB) | Maximum payload size of a single gRPC frame the server accepts. A request declaring a larger frame is rejected with `RESOURCE_EXHAUSTED` before the body is read, preventing OOM attacks. Pass `-1` to disable (not recommended). |
| `WithMaxConns(n)` | `10000` | Maximum concurrent TCP connections across HTTP + gRPC. When the cap is reached, new connections are immediately closed (reset). Prevents connection-flood attacks from exhausting the file descriptor limit. Pass `-1` to disable (not recommended). |

Environment variable fallbacks (used when the corresponding option is not set):

| Env var | Maps to |
|---|---|
| `GONACOS_REDIS_ADDR` | `WithRedisAddr` |
| `GONACOS_DATA_DIR` | `WithDataDir` |
| `GONACOS_SNAPSHOT_INTERVAL` | `WithSnapshotInterval` |
| `GONACOS_STATE_REFRESH_INTERVAL` | `WithStateRefreshInterval` |
| `GONACOS_AUTH_REQUIRED` | `WithAuthRequired` for embedders; CLI chooses its policy explicitly |
| `GONACOS_ADMIN_PASSWORD` | `WithAdminPassword` |
| `GONACOS_SNAPSHOT_ENCRYPTION_KEY` | `WithSnapshotEncryptionKey`, standard Base64 encoding of 32 bytes |
| `GONACOS_AUTH_SECRET` | `WithAuthSecret` |
| `GONACOS_TLS_CERT_FILE` + `GONACOS_TLS_KEY_FILE` | `WithTLS` |
| `GONACOS_STRICT_SNAPSHOT` | `WithStrictSnapshot` (`1`/`true`/`yes` to enable) |
| `GONACOS_HTTP_RATE_RPS` | `WithHTTPRateLimit` (burst defaults to 2x rps) |
| `GONACOS_HTTP_MAX_BODY` | `WithHTTPMaxBody` |
| `GONACOS_HTTP_WRITE_TIMEOUT` | `WithHTTPWriteTimeout` |
| `GONACOS_HTTP_IDLE_TIMEOUT` | `WithHTTPIdleTimeout` |
| `GONACOS_HTTP_VERBOSE_LOG` | `WithHTTPVerboseLog` (`1`/`true`/`yes` to enable) |
| `GONACOS_LOGIN_MAX_FAILURES` | `WithLoginThrottle` (also sets `GONACOS_LOGIN_FAIL_WINDOW` and `GONACOS_LOGIN_LOCKOUT_DURATION`; both default when only MAX_FAILURES is set) |
| `GONACOS_LOGIN_FAIL_WINDOW` | `WithLoginThrottle` fail window (Go duration; default `5m`) |
| `GONACOS_LOGIN_LOCKOUT_DURATION` | `WithLoginThrottle` lockout duration (Go duration; default `15m`) |
| `GONACOS_SNAPSHOT_BACKUP_COUNT` | `WithSnapshotBackupCount` (int; default `0` = no rotation) |
| `GONACOS_SHUTDOWN_TIMEOUT` | `WithShutdownTimeout` (Go duration; default `30s`; `-1` = wait forever) |
| `GONACOS_GRPC_MAX_FRAME_BYTES` | `WithGRPCMaxFrameBytes` (int bytes; default `4194304` = 4 MiB; `-1` = unlimited, not recommended) |
| `GONACOS_MAX_CONNS` | `WithMaxConns` (int; default `10000`; `-1` = unlimited, not recommended) |
| `GONACOS_LOG_LEVEL` | `WithLogLevel` (case-insensitive: `DEBUG`, `INFO`, `WARN`, `ERROR`; default `INFO`; unknown values fall back to `INFO` so a typo never suppresses all logs) |

## Production hardening

The CLI enables authentication and strict snapshot loading by default.
Embedding defaults remain compatible. Configure the additional protections
below through options or environment variables for your deployment.

- **Per-IP rate limiting** (`WithHTTPRateLimit`): token-bucket limiter using
  `golang.org/x/time/rate`. Honors `X-Forwarded-For` so deployments behind a
  layer-7 proxy get per-client buckets. Idle buckets are reaped every 5
  minutes so a spoofed-IP attack can't grow the bucket map unbounded.
  Legitimate SDK traffic is low-volume per client, so a `100 rps / 200 burst`
  cap is generous. The same limiter is wired into the gRPC server, so a
  single client IP shares one bucket across both protocols — an SDK client
  cannot bypass its HTTP quota by switching to gRPC.
- **Request body cap** (`WithHTTPMaxBody`, default 10 MiB): wraps the request
  body in `http.MaxBytesReader` so an oversized POST returns 413 instead of
  OOMing the server.
- **HTTP timeouts** (`WithHTTPWriteTimeout` 30s, `WithHTTPIdleTimeout` 120s):
  prevent slowloris-style attacks and reclaim idle keep-alive connections.
  `ReadHeaderTimeout` is hardcoded to 5s.
- **Readiness probe** (`GET /v3/console/health/readiness`,
  `GET /v3/admin/core/state/readiness`): checks Redis connectivity and the Config/Auth records,
  returning 503 when storage is unreachable, missing or corrupt. Load balancers should
  gate traffic on this endpoint — a node that can't persist state should not
  receive writes. Liveness (`/liveness`) is unchanged: it returns 200 as
  long as the process is alive, regardless of dependency state.
- **Per-request access log**: one line per request with method, path,
  status, bytes, duration, and remote address. Health and metrics probes are
  excluded by default to keep the signal-to-noise ratio high;
  `WithHTTPVerboseLog(true)` opts into full logging.
- **Prometheus metrics** at `GET /metrics`: standard text exposition format
  suitable for the default `prometheus.yml` `metrics_path: /metrics`. Exposes
  Go runtime metrics (`process_*`), push-path counters
  (`gonacos_push_total{type=config|service}`), and subscription gauges
  (`gonacos_config_subscriptions`, `gonacos_service_subscriptions`). An
  admin-only mirror is also available at `GET /v3/admin/ops/metrics`.
- **Security response headers**: every response carries `nosniff`,
  `X-Frame-Options: SAMEORIGIN`, `Referrer-Policy`, and `X-XSS-Protection: 0`.
  Under TLS, `Strict-Transport-Security` is added. Inner handlers can
  override any header per-route.
- **Request tracing** (`X-Request-Id`): every response carries a
  process-unique correlation ID that is also logged in the access log, so an
  operator can correlate a specific response to its log entry.
- **Login brute-force protection** (`WithLoginThrottle`): per-(client-IP,
  username) lockout after N consecutive failures within a window. Locked
  pairs receive 429 with `Retry-After` without calling the login handler.
- **Panic recovery** (HTTP + gRPC): a panicking handler produces a structured
  500 (HTTP) or gRPC INTERNAL status (code 13) carrying the request ID, plus
  a log line with the stack trace. The server stays up.
- **Atomic snapshot writes + backup rotation** (`WithSnapshotBackupCount`):
  disk dumps are written via temp-file-then-rename so a crash mid-write
  cannot corrupt the dump file. When `n > 0`, the prior N snapshots are
  retained as `snapshot.json.1`, `snapshot.json.2`, ... so a corrupted
  latest snapshot can be recovered from the previous one.
- **gRPC frame size cap** (`WithGRPCMaxFrameBytes`, default 4 MiB): a peer
  declaring a larger frame is rejected with `RESOURCE_EXHAUSTED` before any
  body allocation, so a malicious client cannot drive the process into OOM
  by claiming a 4 GiB body. Matches the standard gRPC client default.
- **gRPC rate limiting** (shares the HTTP limiter): the same per-IP
  token-bucket covers both protocols, so an SDK client cannot bypass its
  HTTP quota by switching to gRPC. Denied requests return
  `RESOURCE_EXHAUSTED` without invoking the handler.
- **gRPC slowloris protection**: the HTTP/2 server enforces
  `ReadHeaderTimeout` 5s and `IdleTimeout` 5m, so a slow-reading or idle
  peer cannot hold a connection open indefinitely.
- **Shutdown timeout** (`WithShutdownTimeout`, default 30s): bounds the
  graceful-shutdown window so a stuck handler cannot block a rolling
  restart. In-flight handlers get up to 30s to complete; after that,
  connections are forcibly closed.
- **Request & latency metrics**: `gonacos_http_requests_total{method,status}`,
  `gonacos_grpc_requests_total{method,status}`,
  `gonacos_http_request_duration_seconds{method}`, and
  `gonacos_grpc_request_duration_seconds{method}` let operators build
  request-rate, error-rate, and p99-latency panels in Grafana without
  parsing logs.
- **Resource metrics**: `gonacos_namespaces_total`, `gonacos_configs_total`,
  `gonacos_services_total`, `gonacos_instances_total`, `gonacos_users_total`,
  and `gonacos_grpc_connections` expose current resource counts and active
  push-stream counts so operators can see capacity at a glance.

## Project layout

```text
gonacos/
  cmd/gonacos/          server binary entry point
  cmd/gonacos-contract/ contract manifest generator/verifier
  pkg/server/           embeddable server (New, Start, Shutdown, Services)
  pkg/app/              HTTP handler and gRPC adapter assembly
  pkg/client/           HTTP client and environment parsing
  pkg/config/           configuration service
  pkg/naming/           service discovery and instance health
  pkg/namespace/        namespace service
  pkg/auth/             users, roles, permissions, tokens
  pkg/cluster/          membership and Redis pub/sub sync
  pkg/store/            snapshot coordinator, Redis persistence, embedded Redis
  pkg/ai/               AI registry (prompts, skills, agentspecs, MCP, A2A)
  pkg/protocol/         v3 HTTP result envelope
  pkg/protocol/grpc/    v3 gRPC codec, server, dispatcher, push
  pkg/contract/         OpenAPI/proto contract manifest tooling
  pkg/observability/    metrics registry
  pkg/web/              console UI static assets
  api/openapi/          pinned upstream OpenAPI specs + generated manifest
  api/proto/            pinned upstream gRPC service proto
  docs/                 design and acceptance documents
  test/                 cluster, sdkcompat, and playwright integration tests
```

## Module

- Module path: `github.com/godeps/gonacos`
- Go version: 1.26+

## Documentation

- [Technical Design](docs/technical-design.md)
- [Test and Acceptance Plan](docs/test-acceptance-plan.md)
- [Operations Guide](docs/operations.md)
- [Cluster Design](docs/cluster-design.md)
- [中文技术方案](docs/技术方案.md)
- [中文测试验收方案](docs/测试验收方案.md)

## Compatibility

- Pinned to Nacos v3.2.2 OpenAPI (`api/openapi/upstream/*.zh.json`) and gRPC
  proto (`api/proto/nacos_grpc_service.proto`).
- The upstream Go SDK `github.com/nacos-group/nacos-sdk-go/v2` works as a
  client. See `test/sdkcompat` for the compatibility suite.

## License

gonacos is licensed under the [Apache License, Version 2.0](LICENSE). This grant covers the project-authored contributions in repository history, including commit `514208bd40a131b5badb830bff2daf704ab97ee9`. Third-party files retain their existing copyright and license notices; see [NOTICE](NOTICE).
