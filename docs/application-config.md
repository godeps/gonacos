# 应用配置接入

GoNacos 可以独立管理应用配置，也可以通过 `pkg/server` 嵌入 Go 服务。
应用可以使用官方 Nacos Go SDK 订阅变化，使用 `pkg/client` 读写单项配置，或用
`gonacos run` 在启动时注入环境变量。

## 组织配置

建议把环境、项目和配置文件分别映射为以下三个字段：

| 字段 | 用途 | 示例 |
|---|---|---|
| Namespace ID | 区分运行环境 | `dev`、`staging`、`prod` |
| Group | 区分项目 | `hobby`、`tally`、`mero` |
| Data ID | 一份配置 | `app.env`、`app.yaml`、`routing.json` |

新实例自带 `public` 命名空间和 `DEFAULT_GROUP` 默认组。使用其他命名空间前，
在控制台创建对应 ID。以下命令先使用默认命名空间，便于直接验证。

## 启动独立服务

`gonacos serve` 默认要求业务接口认证，并在快照恢复失败时停止启动。
新数据目录需要提供管理员密码；已有数据中的管理员密码继续有效，启动参数不会重置它。
嵌入 API 保留原有默认行为，调用方需要显式设置 `server.WithAuthRequired(true)`。

下面是 Bash 示例。密码由操作者指定；签名密钥和加密密钥只需创建一次，后续启动复用。

```bash
umask 077
mkdir -p .gonacos/credentials
read -r -s -p 'Administrator password: ' gonacos_admin_password
printf '\n'
printf '%s\n' "$gonacos_admin_password" > .gonacos/credentials/admin-password
unset gonacos_admin_password
openssl rand -hex 32 > .gonacos/credentials/auth-secret
openssl rand -base64 32 > .gonacos/credentials/snapshot-key

./gonacos serve 127.0.0.1:8848 \
  --data-dir .gonacos/data \
  --admin-password-file .gonacos/credentials/admin-password \
  --auth-secret-file .gonacos/credentials/auth-secret \
  --snapshot-key-file .gonacos/credentials/snapshot-key
```

控制台地址：`http://127.0.0.1:8848/v3/console/ui`。用户名为 `nacos`，密码为上面指定的值。
HTTP 端口为 8848，gRPC 默认端口为 9848；可用 `--grpc-addr` 单独指定。
远程接入可配置 `GONACOS_TLS_CERT_FILE` 和 `GONACOS_TLS_KEY_FILE`，或由受控代理提供 TLS。
加密密钥应另行备份；只有数据文件而没有原密钥时，无法恢复密文快照。

仅在本地开发需要兼容匿名访问时使用：

```bash
./gonacos serve 127.0.0.1:8848 --allow-anonymous --data-dir .gonacos/dev-data
```

`--allow-anonymous` 恢复原有开发访问方式；管理员接口仍要求管理员登录。
它不关闭快照错误检查。CLI 显式选择认证策略，不通过 `GONACOS_AUTH_REQUIRED=false` 隐式改变默认值。

## 发布、获取和删除配置

另开终端，在仓库目录执行。以下管理员账号用于初次验证，应用接入时应使用后文的独立账号。

```bash
export GONACOS_SERVER=http://127.0.0.1:8848
export GONACOS_USERNAME=nacos

printf 'APP_NAME=hobby\nHTTP_ADDR=127.0.0.1:8080\nLOG_LEVEL=info\n' |
  ./gonacos config publish --data-id app.env --type text --file - \
    --password-file .gonacos/credentials/admin-password

./gonacos config get --data-id app.env \
  --password-file .gonacos/credentials/admin-password

./gonacos config get --data-id app.env --out .gonacos/app.env \
  --password-file .gonacos/credentials/admin-password

./gonacos config delete --data-id obsolete.env \
  --password-file .gonacos/credentials/admin-password
```

`get` 默认把内容写入标准输出，适合管道使用；`--out` 使用临时文件和重命名写入，
在 Unix 上创建权限为 `0600` 的文件。`publish --file -` 从标准输入读取。
发布和删除命令只输出执行结果，不输出配置值。

公共连接参数包括 `--server`、`--namespace`、`--group`、`--data-id`、
`--username`、`--password-file`、`--token-file` 和 `--timeout`。
相应环境变量为 `GONACOS_SERVER`、`GONACOS_NAMESPACE`、`GONACOS_GROUP`、
`GONACOS_USERNAME`、`GONACOS_PASSWORD`、`GONACOS_TOKEN`。

认证文件优先于环境变量，不能同时指定两种认证文件。没有认证文件时，`GONACOS_TOKEN`
优先于用户名和密码。CLI 不保存登录凭据；用户名和密码换取的令牌由客户端在内存中管理。
静态令牌到期后需要调用方更新。

## 启动时注入环境变量

应用继续从环境变量读取配置，只需调整启动命令：

```bash
./gonacos run --namespace prod --group hobby --data-id app.env \
  --username hobby-runtime --password-file /etc/hobby/gonacos.password \
  --format dotenv -- ./hobby
```

执行顺序为：获取配置、校验所有键值、合并环境变量、启动应用。
认证失败、配置不存在或格式错误时，应用不会启动。配置只保存在内存中，不自动生成 `.env` 文件。
默认以远程配置覆盖同名本地环境变量；`--prefer-local` 改为保留本地已有的值，包括空字符串。

必须用 `--` 分隔 GoNacos 参数与应用命令。应用直接启动，不经过 shell；参数仍遵循当前 shell
在启动 GoNacos 前的正常展开规则。配置内容中的 `${VAR}`、`$(...)` 和反引号不会被执行或展开。
CLI 不把自身继承的 `GONACOS_TOKEN`、`GONACOS_PASSWORD`、管理员密码、签名密钥、
快照加密密钥和快照 HMAC 密钥传给应用。远程配置中显式定义的变量按配置处理。

应用退出时返回其退出码。Unix 上按原始 SIGINT/SIGTERM 通知整个应用进程组，
最长等待 10 秒后强制结束组内剩余进程；被信号终止时返回 `128 + 信号编号`。
Windows 当前终止直接子进程，不提供 Unix 的进程组保证。
此命令面向非交互、以前台方式运行的服务，可使用管道或文件输入；不支持需要前台 TTY
读输入的交互 shell，也不追踪应用主动通过 `setsid` 等方式脱离进程组的守护进程。
运行中的进程不会因为配置修改而自动更新环境变量；需要实时变化时，使用官方 SDK 的监听接口，
并由应用决定如何替换内存配置、重建连接或重启任务。

### 支持的环境格式

| 格式 | 接受的内容 | 拒绝的内容 |
|---|---|---|
| `dotenv` / `env` | `KEY=value`，可选 `export`，单引号字面值，双引号中的常见转义 | 重复键、无效变量名、物理跨行引号值 |
| `json` | 一个对象，所有值均为字符串 | 数字、布尔、null、嵌套对象和数组 |
| `yaml` / `yml` | 一个平面映射，值为字符串、布尔或数字；支持 `\|` 多行字符串 | null、嵌套、别名、多文档 |

所有格式均拒绝重复键和 NUL 字符，不返回部分解析结果。环境变量名遵循
`[A-Za-z_][A-Za-z0-9_]*`。输入上限为 8 MiB；操作系统仍有自身的进程环境大小限制。

如果未指定 `--format`，CLI 先参考配置类型，再尝试 `.env`、`.json`、`.yaml`、`.yml` 后缀。
GoNacos 把 dotenv 内容存为 `text`，建议这类配置使用 `.env` 后缀或显式设置 `--format dotenv`。
未知格式会报错。`.env.production` 这类后缀需要显式指定格式。
可执行文件按 GoNacos 自身的 `PATH` 查找；配置中的 `PATH` 仅传入子进程。需要指定安装位置时使用绝对路径。

## Go 应用直接引用

```go
package main

import (
    "context"
    "log"
    "os"
    "time"

    "github.com/godeps/gonacos/pkg/client"
)

func main() {
    c, err := client.New(client.Options{
        ServerURL: os.Getenv("GONACOS_SERVER"),
        Username:  os.Getenv("GONACOS_USERNAME"),
        Password:  os.Getenv("GONACOS_PASSWORD"),
        Timeout:   5 * time.Second,
    })
    if err != nil { log.Fatal(err) }
    cfg, err := c.Get(context.Background(), client.ConfigKey{
        NamespaceID: "prod", GroupName: "hobby", DataID: "app.env",
    })
    if err != nil { log.Fatal(err) }
    values, err := client.ParseEnvironment(cfg.Content, "dotenv")
    if err != nil { log.Fatal(err) }
    // 把 values 交给应用自己的配置初始化函数；不要记录敏感值。
    _ = values
}
```

`Client` 可被多个 goroutine 共享。用户名和密码在首次请求时登录，按服务端返回的
`tokenTtl` 提前续期；静态 `Token` 不自动续期。用户名密码模式收到 401 时，当前请求返回失败，下次调用会重新登录；
不会自动重放失败的写请求，403 也不会清除令牌。`Options` 中的两种认证方式互斥。
请求支持 context 取消和超时；错误字符串不带服务端正文或配置值。
调用方可用 `errors.Is(err, client.ErrNotFound/ErrUnauthorized/ErrForbidden)` 判断常见错误。
`Publish`、`Delete` 使用 console 的单项接口，因此普通账号也可以按授权范围操作。

新客户端只提供单项读写和格式处理。需要 Nacos 的监听、服务发现等功能时，继续使用
`github.com/nacos-group/nacos-sdk-go/v2`。需要进程内服务时，使用 `pkg/server`；
通过 `Services()` 直接调用服务属于宿主进程的可信操作，不经过网络认证中间件。

## 应用账号与权限

管理员可以在控制台创建用户、角色和权限，再把角色分配给用户。
配置权限资源由 `namespace:group:config/dataId` 表示，操作为 `r`、`w` 或 `rw`。

| 示例资源 | 权限 | 用途 |
|---|---|---|
| `prod:hobby:config/app.env` | `r` | Hobby 运行时读取一个配置 |
| `prod:hobby:config/*` | `r` | Hobby 读取本项目的所有配置 |
| `prod:hobby:config/*` | `rw` | 发布程序维护本项目配置 |
| `dev:*:config/*` | `rw` | 开发环境的配置维护 |

通配只支持整段 `*`；包含特殊字符的名称使用 `auth.ConfigResource(namespace, group, dataID)`
生成准确的资源字符串，避免手工拼接。权限检查使用用户当前状态与角色；删除角色绑定、
禁用用户或修改密码后，旧令牌不能继续取得相应访问。gRPC 推送在发送前重新检查权限。

当前严格模式中，配置列表、批量操作、历史、导入导出、命名服务、AI 和系统管理接口
要求管理员身份。普通应用账号可读写被授权的单项配置，并通过 SDK 监听这些配置。
`/v3/admin/*` 继续保持管理员语义。健康检查、登录和控制台静态页面可匿名访问。

## 存储与恢复

### 配置和身份修改的保存方式

`server.New` 默认给配置、用户、角色和权限接入事务存储，写入确认后才返回成功。
单实例分别写入 `<dataDir>/state/config.json`、`auth.json` 和 `manifest.json`；
外部 Redis 分别使用 `gonacos:state:config`、`gonacos:state:auth` 和
`gonacos:state:manifest`。全量快照仍保存其他服务，也用于导出和首次迁移。

文件后端通过跨进程文件锁、临时文件同步、原子替换和目录同步保存新版本。
Redis 后端使用 WATCH 和 MULTI/EXEC；只有明确的并发冲突会重新读取并重试。
如果提交可能已成功，但确认丢失，返回 `store.ErrStateCommitUncertain`。
调用方应先读取确认实际状态，再决定是否重试，避免重复写入历史记录。

每次网络配置读取和权限检查都会读取已提交的状态。节点 A 撤销权限或修改密码并返回成功后，
B/C 的下一次权限检查会使用新状态。已经通过检查的在途请求不会被追溯取消。
存储断连、记录缺失、记录损坏或检测到 revision 回退时，HTTP 返回 503，
gRPC 返回服务错误；不会按旧缓存放行或把故障当作配置不存在。

Redis Pub/Sub 触发配置刷新；漏掉通知时，后台默认每秒读取一次已提交状态，
恢复配置监听通知。`GONACOS_STATE_REFRESH_INTERVAL` 或
`server.WithStateRefreshInterval` 可修改间隔，负值关闭后台轮询。
关闭轮询后，请求时的配置读取和权限检查仍读取存储。

外部 Redis 的断电恢复和故障切换结果取决于 RDB/AOF 与复制设置。
本次修改不保证 Redis 自身回退时仍保留所有已确认写入。
命名、命名空间、AI 注册等服务仍按快照周期保存，默认 30 秒；
它们不具备本节配置与身份事务的保存语义。

### 密钥与备份

`WithSnapshotEncryptionKey` 接受原始 32 字节密钥；
`GONACOS_SNAPSHOT_ENCRYPTION_KEY` 和 `--snapshot-key-file` 接受标准 Base64。
AES-256-GCM 同时保护独立状态记录和全量快照。启用 HMAC 后，新快照的校验标签
与数据保存在同一封装中；读取仍兼容旧 JSON 快照和旧 `.hmac` 文件。
错误密钥、缺失密钥、损坏或不支持的加密格式会拒绝启动，原数据不会被新实例覆盖。

多节点必须共用签名密钥；启用加密或 HMAC 时，相应密钥也必须一致。
认证模式连接外部 Redis 时，缺少显式签名密钥会拒绝启动。
相同用户名和密码不能代替共享身份记录；不同 bcrypt 散列会产生不同凭据指纹。

单实例离线备份应在停服后保存整个数据目录及另行保管的密钥。
外部 Redis 模式不使用本地数据目录保存这些记录，应备份 Redis 数据及密钥，包含三个
`gonacos:state:*` 记录和其他服务使用的 `gonacos:snapshot`。
在线使用管理员 HTTP 备份接口。只复制 `snapshot.json` 可能遗漏快照之后的最新配置与身份修改。
HTTP 导出和 `Server.Snapshot()` 返回未加密 JSON，含配置值和密码散列；
已有明文备份不会因开启加密自动重写，Redis 通知也没有因此加密。传输应使用受控网络和 TLS。

### 升级与恢复

首次升级应先备份并停止所有旧节点，再启用新二进制，保留原有密钥。
启动时读取旧快照，随后仅在尚未建立独立状态时导入配置和身份记录。
迁移完成后，独立状态优先；旧快照不能恢复已删除的配置或撤销的权限。
迁移标记存在但任一状态记录缺失时会拒绝启动，不能通过删除状态文件来重置管理员。

旧二进制不认识新状态文件或新快照封装。回退应恢复升级前的二进制、数据备份和原密钥，
不能让旧节点与新节点同时写同一 Redis。已经使用此格式的后续同格式升级可以逐台进行，
就绪检查成功后再恢复该节点流量。

显式恢复备份会把配置和身份作为新的 revision 提交，并替换相应服务状态。
恢复旧身份备份会恢复旧密码和权限，符合旧凭据且未过期的 token 可能重新有效。
全量恢复会先校验各服务输入，但各服务的提交并非一个跨服务事务；
中途失败时已完成的服务可能已经变化，应检查状态后再决定后续操作。
备份时任何服务读取失败都会返回错误，不会把缺少服务的 JSON 标成成功备份。

### 直接引用存储接口

仅调用 `config.NewService()` 或 `auth.NewService()` 仍使用内存，方便嵌入和测试。
需要自主管理保存位置时，可显式绑定：

```go
backend, err := store.NewFileStateStore("/var/lib/myapp/config.json", store.StateOptions{
    Name: "config",
    EncryptionKey: encryptionKey, // 原始 32 字节；nil 表示不加密
})
if err != nil { return err }
svc := config.NewService()
defer svc.Stop()
if err := svc.AttachStateStore(ctx, backend, true); err != nil { return err }
return svc.PublishContext(ctx, config.PublishRequest{
    NamespaceID: "public", GroupName: "DEFAULT_GROUP",
    DataID: "app.env", Content: "LOG_LEVEL=info", Type: "text",
})
```

`initialize=true` 仅允许在记录不存在时以当前内存状态创建记录；恢复已有部署应使用
`false`，避免把意外丢失的记录当作新数据。Server 已用迁移标记管理这一点。
自行调用 `NewRedisStateStore` 时，Redis 客户端需设置
`ContextTimeoutEnabled: true` 与 `MaxRetries: -1`，确保请求取消有效且不自动重放结果未知的提交。
Context 方法保留错误类型，存储失败可以用 `errors.Is(err, store.ErrStateUnavailable)` 判断。

当前每个服务以整份 JSON 保存和校验状态，适合先验证实际配置规模与更新频率后使用；
本轮未给出大规模配置或高频写入的性能结论。Linux 已覆盖进程中断恢复，
Windows 的实际验证范围以对应验证记录为准。

## 修改范围与验证方法

实现分为四部分：`pkg/client` 负责独立 HTTP 接入与格式处理，`cmd/gonacos` 负责进程启动，
`pkg/auth`、`pkg/app` 和 `pkg/server` 负责普通 HTTP/gRPC 权限，`pkg/store` 负责状态事务、快照保存和加密。
原有 native config 授权回调保持独立，嵌入调用方可以继续使用它。

```bash
go test -race ./cmd/gonacos ./pkg/client ./pkg/auth ./pkg/app ./pkg/server ./pkg/store ./pkg/protocol/grpc
go build -o /tmp/gonacos-integration ./cmd/gonacos
GONACOS_BINARY=/tmp/gonacos-integration go test -count=1 ./test/sdkcompat ./test/aie2e ./test/cluster ./test/configflow
```

子进程集成测试只有在显式设置 `GONACOS_BINARY` 时运行。它们使用独立数据目录和测试账号，
集群测试启动临时 Redis，不连接已有 Redis 实例。未设置变量时会明确跳过。
单元测试覆盖权限隔离和撤权、凭据与响应错误、环境格式、子进程行为、加密恢复及损坏数据处理。
首轮结果见[应用接入验证记录](config-workflows-verification.md)，本轮结果见[状态保存验证记录](durable-state-verification.md)。
