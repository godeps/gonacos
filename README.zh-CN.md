# GoNacos

[English](README.md) | [中文](README.zh-CN.md)

GoNacos 是用 Go 实现、面向 Nacos v3 HTTP 和 gRPC 协议的配置与服务发现系统。它支持官方 `nacos-group/nacos-sdk-go/v2` 客户端，可以独立运行，也可以作为库嵌入其他 Go 程序。具体兼容范围见文末说明。

## 特性

- **v3 协议兼容**:HTTP(`/v3/admin`、`/v3/console`、`/v3/client`、`/v3/auth`)和 gRPC(`Request`、`RequestStream`、`BiRequestStream`)参考 Nacos v3.2.2。
- **配置服务**:发布/查询/删除/列表、批量监听、历史、克隆、导入/导出、Beta/Gray 发布。
- **命名服务**:实例注册/注销、服务列表/发现、订阅推送、健康检查、临时实例租约。
- **鉴权**:用户、角色、权限,HMAC token 登录,RBAC 授权。
- **命名空间**:CRUD,默认内置 `public` 命名空间。
- **集群**:standalone(内嵌 miniredis)或基于 Redis pub/sub 的多节点同步。
- **AI 注册中心**:prompts、skills、agent specs、MCP servers、A2A agents(Nacos AI 扩展)。
- **应用接入**:`pkg/client` 单项配置读写，`gonacos config` 命令，`gonacos run` 启动注入。
- **持久化**：配置和身份数据使用文件或 Redis 事务保存；全量快照用于导出、迁移和其他服务保存。
- **可嵌入**:`import "github.com/godeps/gonacos/pkg/server"` 即可在自己进程内跑一个 Nacos 兼容服务。

## 安装

作为库:

```sh
go get github.com/godeps/gonacos@latest
```

作为二进制:

```sh
git clone https://github.com/godeps/gonacos
cd gonacos
make build
```

## 快速开始（二进制）

CLI 默认要求业务请求登录。首次启动设置自己选定的管理员密码，用户名为 `nacos`。
已有数据继续使用原管理员凭据；启动参数不会重置密码。

```bash
make build
read -r -s -p 'Administrator password: ' GONACOS_ADMIN_PASSWORD
printf '\n'
export GONACOS_ADMIN_PASSWORD
./gonacos serve 127.0.0.1:8848
```

控制台：`http://127.0.0.1:8848/v3/console/ui`。健康检查仍可匿名访问。
长期运行时建议使用密码文件及稳定的签名、加密密钥，具体步骤见[应用配置接入](docs/application-config.md)。

另开终端，密码文件填写上面选定的密码：

```bash
export GONACOS_SERVER=http://127.0.0.1:8848
export GONACOS_USERNAME=nacos
./gonacos config publish --data-id app.env --file ./app.env \
  --password-file /path/to/gonacos.password
./gonacos run --data-id app.env --format dotenv \
  --password-file /path/to/gonacos.password -- ./your-app
```

`run` 在启动前校验配置，把变量传入应用并返回应用退出码，不对配置执行 shell 求值。
运行中的进程不会自动更新环境变量；实时变更使用官方 SDK 监听。
本地开发可显式使用 `--allow-anonymous`。嵌入 API 保持原默认行为，
需要认证时设置 `WithAuthRequired(true)`。

配置和身份修改在存储确认后返回成功。多节点每次鉴权读取当前权限，存储故障返回服务错误。
独立状态文件、共享密钥、升级及恢复方法见[应用配置接入](docs/application-config.md#存储与恢复)。

## 嵌入到你的程序

`import "github.com/godeps/gonacos/pkg/server"`,构造 `*server.Server`:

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

## 配置

选项(`server.With*`):

| 选项 | 默认值 | 说明 |
|---|---|---|
| `WithAddr(addr)` | `:8848` | HTTP 监听地址。用 `:0` 让内核选空闲端口,`HTTPAddr()` 返回实际端口。 |
| `WithGRPCAddr(addr)` | 派生(`HTTP+1000`) | gRPC 监听地址。用 `:0` 让内核选空闲端口,`GRPCAddr()` 返回实际端口。 |
| `WithRedisAddr(addr)` | `""`(内嵌) | Redis 地址。空 = 内嵌 miniredis(standalone)。非空 = 外部 Redis + 集群同步。 |
| `WithDataDir(dir)` | `<root>/.gonacos/data` | 单实例状态文件和快照目录。`WithRedisAddr` 设置时忽略。 |
| `WithSnapshotInterval(d)` | `30s` | 全量快照间隔；配置和身份修改单独提交。 |
| `WithStateRefreshInterval(d)` | `1s` | Redis 模式恢复遗漏的配置通知；负值关闭后台刷新。 |
| `WithRoot(root)` | `.` | 项目根目录,用于 OpenAPI 接口枚举(为未实现端点注册 501 stub)。 |
| `WithAuthRequired(bool)` | 嵌入默认 `false`，CLI 默认 `true` | 普通 HTTP/gRPC 业务认证，单项配置按资源授权。 |
| `WithAdminPassword(password)` | 无 | 新实例管理员密码；严格模式首次启动必须提供。 |
| `WithSnapshotEncryptionKey(key)` | 不加密 | 原始 32 字节 AES-GCM 密钥，加密独立状态记录和全量快照。 |
| `WithAuthSecret(secret)` | 每进程随机 | HMAC-SHA256 token 签名密钥。多节点集群必须设置相同密钥,才能互相校验 token。 |
| `WithTLS(certFile, keyFile)` | `""`(明文) | PEM 编码的证书 + 私钥,HTTP 和 gRPC 同时启用 TLS。gRPC 通过 ALPN 协商 HTTP/2。 |
| `WithLogger(l)` | stderr 经 `log` 输出 | 注入结构化日志(zap、zerolog、slog),包装成 `Logger` 接口即可。 |
| `WithStrictSnapshot(bool)` | `false` | 为 `true` 时,快照加载失败会让 `New` 返回错误,而不是以空状态启动。 |
| `WithHTTPRateLimit(rps, burst)` | `0`(禁用) | 按 client IP 的令牌桶 HTTP 限流。支持 `X-Forwarded-For`,适配 7 层代理。生产推荐:`100, 200`。 |
| `WithHTTPMaxBody(bytes)` | `10485760`(10 MiB) | HTTP 请求体最大字节数。超限返回 413。传 `-1` 禁用(不推荐)。 |
| `WithHTTPWriteTimeout(d)` | `30s` | HTTP 响应写超时。传 `-1` 禁用。 |
| `WithHTTPIdleTimeout(d)` | `120s` | HTTP keep-alive 空闲超时。传 `-1` 禁用。 |
| `WithHTTPVerboseLog(bool)` | `false` | `true` 时记录每条 HTTP 请求(含 health/metrics 探针)。`false` 时排除嘈杂路径。 |

环境变量 fallback(未设置对应选项时使用):

| 环境变量 | 对应选项 |
|---|---|
| `GONACOS_REDIS_ADDR` | `WithRedisAddr` |
| `GONACOS_DATA_DIR` | `WithDataDir` |
| `GONACOS_SNAPSHOT_INTERVAL` | `WithSnapshotInterval` |
| `GONACOS_STATE_REFRESH_INTERVAL` | `WithStateRefreshInterval` |
| `GONACOS_AUTH_REQUIRED` | 嵌入 API 的 `WithAuthRequired`；CLI 使用显式策略 |
| `GONACOS_ADMIN_PASSWORD` | `WithAdminPassword` |
| `GONACOS_SNAPSHOT_ENCRYPTION_KEY` | `WithSnapshotEncryptionKey`，标准 Base64 编码的 32 字节密钥 |
| `GONACOS_AUTH_SECRET` | `WithAuthSecret` |
| `GONACOS_TLS_CERT_FILE` + `GONACOS_TLS_KEY_FILE` | `WithTLS` |
| `GONACOS_STRICT_SNAPSHOT` | `WithStrictSnapshot`(`1`/`true`/`yes` 启用) |
| `GONACOS_HTTP_RATE_RPS` | `WithHTTPRateLimit`(burst 默认 2x rps) |
| `GONACOS_HTTP_MAX_BODY` | `WithHTTPMaxBody` |
| `GONACOS_HTTP_WRITE_TIMEOUT` | `WithHTTPWriteTimeout` |
| `GONACOS_HTTP_IDLE_TIMEOUT` | `WithHTTPIdleTimeout` |

## 运行保护

CLI 默认要求认证并检查快照恢复错误；嵌入模式保留兼容默认。其他运行保护可通过选项或环境变量配置。

- **按 IP 限流**(`WithHTTPRateLimit`):基于 `golang.org/x/time/rate` 的令牌桶。支持 `X-Forwarded-For`,7 层代理后也能按真实客户端分桶。每 5 分钟清理空闲桶,防止伪造 IP 攻击下桶数无限增长。SDK 单客户端流量低,`100 rps / 200 burst` 即足够。
- **请求体上限**(`WithHTTPMaxBody`,默认 10 MiB):用 `http.MaxBytesReader` 包裹请求体,超限返回 413,防止 OOM。
- **HTTP 超时**(`WithHTTPWriteTimeout` 30s、`WithHTTPIdleTimeout` 120s):防 slowloris 攻击,回收空闲 keep-alive 连接。`ReadHeaderTimeout` 固定 5s。
- **就绪探针**(`GET /v3/console/health/readiness`、`GET /v3/admin/core/state/readiness`):检查 Redis 连接及身份、配置状态；不可用或损坏时返回 503。负载均衡器应基于此端点决定是否路由流量——无法持久化的节点不应接收写请求。Liveness(`/liveness`)不变:只要进程存活就返回 200,与依赖状态无关。
- **请求访问日志**:每条请求一行,含 method、path、status、bytes、duration、remote address。默认排除 health 和 metrics 探针;`WithHTTPVerboseLog(true)` 开启全量日志。
- **Prometheus 指标**(`GET /metrics`):标准文本格式,默认 `prometheus.yml` 的 `metrics_path: /metrics` 无需配置即可抓取。包含 Go 运行时指标(`process_*`)、push 路径计数器(`gonacos_push_total{type=config|service}`)、订阅 gauge(`gonacos_config_subscriptions`、`gonacos_service_subscriptions`)。`GET /v3/admin/ops/metrics` 提供管理员侧镜像。

## 项目布局

```text
gonacos/
  cmd/gonacos/          服务端二进制入口
  cmd/gonacos-contract/ 契约 manifest 生成/校验工具
  pkg/server/           可嵌入服务(New、Start、Shutdown、Services)
  pkg/app/              HTTP handler 与 gRPC adapter 组装
  pkg/client/           HTTP client and environment parsing
  pkg/config/           配置服务
  pkg/naming/           服务发现与实例健康
  pkg/namespace/        命名空间服务
  pkg/auth/             用户、角色、权限、token
  pkg/cluster/          成员管理与 Redis pub/sub 同步
  pkg/store/            快照协调器、Redis 持久化、内嵌 Redis
  pkg/ai/               AI 注册中心(prompts、skills、agentspecs、MCP、A2A)
  pkg/protocol/         v3 HTTP result envelope
  pkg/protocol/grpc/    v3 gRPC codec、server、dispatcher、push
  pkg/contract/         OpenAPI/proto 契约 manifest 工具
  pkg/observability/    metrics 注册表
  pkg/web/              控制台 UI 静态资源
  api/openapi/          锁定的上游 OpenAPI spec + 生成的 manifest
  api/proto/            锁定的上游 gRPC service proto
  docs/                 设计与验收文档
  test/                 cluster、sdkcompat、playwright 集成测试
```

## Module

- Module 路径:`github.com/godeps/gonacos`
- Go 版本:1.26+

## 文档

- [Technical Design](docs/technical-design.md)
- [Test and Acceptance Plan](docs/test-acceptance-plan.md)
- [Operations Guide](docs/operations.md)
- [Cluster Design](docs/cluster-design.md)
- [中文技术方案](docs/技术方案.md)
- [中文测试验收方案](docs/测试验收方案.md)

## 兼容性

- 锁定 Nacos v3.2.2 OpenAPI(`api/openapi/upstream/*.zh.json`)和 gRPC proto(`api/proto/nacos_grpc_service.proto`)。
- 上游 Go SDK `github.com/nacos-group/nacos-sdk-go/v2` 可作为客户端。兼容性套件见 `test/sdkcompat`。

## License

gonacos 采用 [Apache License, Version 2.0](LICENSE)。此授权覆盖仓库历史中的项目原创贡献，包括提交 `514208bd40a131b5badb830bff2daf704ab97ee9`。第三方文件保留其原有版权与许可声明；见 [NOTICE](NOTICE)。
