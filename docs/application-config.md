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

`WithSnapshotEncryptionKey` 接受原始的 32 字节密钥；
`GONACOS_SNAPSHOT_ENCRYPTION_KEY` 和 `--snapshot-key-file` 接受它的标准 Base64 表示。
快照使用 AES-256-GCM 和随机 nonce，Redis 的 `gonacos:snapshot` 值与 standalone 的
`snapshot.json` 文件保存同一份密文格式。错误密钥、缺失密钥、密文损坏或未知加密版本
会让启动失败，原数据不会因此被当作新实例覆盖。

为迁移旧数据，读取时仍接受有效的旧 JSON 快照。启用加密后，后续保存写入密文；
以前生成的备份文件不会自动重写。`Server.Snapshot()`、HTTP 备份导出和 Redis pub/sub
事件保持现有格式，不因启用快照加密而全部变成密文。传输仍需使用受控网络和 TLS。

快照仍按间隔保存，默认 30 秒，正常退出时也会保存。写接口成功表示内存状态已更新，
不表示该次写入已经同步写入磁盘。进程崩溃可能丢失上次成功快照之后的更新。
多节点模式使用 Redis pub/sub 异步同步，没有把本次修改变成事务数据库或强一致存储。
当前 Redis 事件同步仅覆盖配置与命名服务，用户、角色和权限不会实时同步。需要统一应用账号管理时，
本轮建议使用单实例。多节点应从同一身份快照初始化并使用同一签名密钥，身份变更后由操作者
统一更新各节点，不能依赖在单个节点撤权来立即停止其他节点的访问。其他运行节点还可能
把旧身份数据重新写入共享快照，所以身份调整应停止所有相关节点，更新同一身份快照后再启动。
相同密码分别新建的账号
可能具有不同的密码散列，因此也不能只配置相同密码就假定令牌可以跨节点使用。

升级已有实例时，先备份原数据和现有密钥，保留原签名密钥，再启用认证。
确认各应用已配置自己的账号后切换启动命令。已有管理员继续使用原密码，
`--admin-password-file` 只用于尚未有管理员的新实例。启用加密前应安排一次可恢复的备份，
并验证在保留原密钥的情况下可以正常重启。升级后旧格式的登录令牌需要重新登录取得；
已有密码快照兼容，native config 静态凭证机制保持原样。

## 修改范围与验证方法

实现分为四部分：`pkg/client` 负责独立 HTTP 接入与格式处理，`cmd/gonacos` 负责进程启动，
`pkg/auth`、`pkg/app` 和 `pkg/server` 负责普通 HTTP/gRPC 权限，`pkg/store` 负责快照加密。
原有 native config 授权回调保持独立，嵌入调用方可以继续使用它。

```bash
go test -race ./cmd/gonacos ./pkg/client ./pkg/auth ./pkg/app ./pkg/server ./pkg/store ./pkg/protocol/grpc
go build -o /tmp/gonacos-integration ./cmd/gonacos
GONACOS_BINARY=/tmp/gonacos-integration go test -count=1 ./test/sdkcompat ./test/aie2e ./test/cluster ./test/configflow
```

子进程集成测试只有在显式设置 `GONACOS_BINARY` 时运行。它们使用独立数据目录和测试账号，
集群测试启动临时 Redis，不连接已有 Redis 实例。未设置变量时会明确跳过。
单元测试覆盖权限隔离和撤权、凭据与响应错误、环境格式、子进程行为、加密恢复及损坏数据处理。
实际执行结果见[验证记录](config-workflows-verification.md)。
