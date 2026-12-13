# 配置与身份状态保存验证记录

验证日期：2026-12-14（Asia/Shanghai）。

起始提交：`a08796d7e3cf681001befbbc363f027121612214`。工作分支：
`feat/durable-config-auth-20261214`。本记录与实现一同提交；GitHub CI 结果见对应 PR 的 Checks。

## 实现范围

配置和身份服务通过独立 StateStore 保存。单实例使用带文件锁的独立文件；
Redis 模式使用独立记录和 WATCH/MULTI/EXEC。服务确认提交后才安装内存状态和发出通知。
身份与配置读取使用已提交状态，故障返回服务错误。旧快照仅用于首次导入和其他服务保存。

新增 Context 方法保留旧 API。网络请求取消会传到存储，本地等待状态锁也支持取消。
全量快照的 HMAC 改为文件内封装，轮换保留主文件；备份不会返回缺少服务的成功结果。
集群成员接口读取真实 Redis 成员，使用实际监听端口，失败返回 503。

## 本地验证结果

环境：Linux amd64，Go 1.27.5，`GOWORK=off`，`GOMAXPROCS=4`。
go.mod 仍声明 Go 1.26.4，GitHub CI 按 go.mod 选择工具链。

| 检查 | 结果 |
|---|---|
| `go test -race -p=2 -count=1 -timeout=180s ./...` | 通过，进程用时 168.67 秒；Server 包 119.003 秒 |
| `go vet -p=2 ./...` | 通过 |
| Linux amd64 `go build ./cmd/gonacos` | 通过 |
| Windows amd64、CGO_ENABLED=0 构建 CLI | 通过；仅交叉编译 |
| `git diff --check` 和 Go 格式检查 | 通过 |
| 真实子进程四组集成测试，开启测试进程 race | 全部通过，合计 31.19 秒 |
| `test/aie2e` | 通过，1.881 秒 |
| `test/cluster` | 通过，12.174 秒 |
| `test/sdkcompat` | 通过，7.511 秒 |
| `test/configflow` | 通过，5.151 秒 |

整仓测试未设置 `GONACOS_BINARY`，需要二进制的测试按原规则跳过；随后构建新的 CLI，
显式设置该变量，实际执行上表四组子进程测试。没有连接已有业务 Redis 或改变运行中的部署。

复现命令：

```sh
GOWORK=off go test -race -p=2 -count=1 -timeout=180s ./...
GOWORK=off go vet -p=2 ./...
GOWORK=off go build -o /tmp/gonacos-durable-test ./cmd/gonacos
GOWORK=off GONACOS_BINARY=/tmp/gonacos-durable-test \
  go test -race -p=1 -count=1 -timeout=120s \
  ./test/aie2e ./test/cluster ./test/sdkcompat ./test/configflow
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 GOWORK=off \
  go build -o /tmp/gonacos-durable-test.exe ./cmd/gonacos
```

现有 CI 的 cluster 测试包直接包含新增进程与多节点用例；本次未改 workflow。
`configflow` 仍由本地显式执行，不把本地结果写成已由 CI 执行。

## 关键场景

### 进程中断与旧快照

`test/cluster/TestAcknowledgedStateSurvivesImmediateKill` 使用独立临时目录和密钥。
先正常退出生成旧加密快照，再将快照间隔设为一小时，执行六次写入确认后的立即 Kill 和重启，
检查配置新建、覆盖、删除及身份修改的结果。旧快照字节保持不变，
重启仍读取最新独立状态。迁移标记存在但状态文件缺失时，启动必须失败。

文件后端测试还覆盖跨对象、独立进程并发写入，以及替换前后进程退出。
重命名前退出保留旧记录，重命名后退出可读取新记录。
快照轮换测试在完成轮换但未写新主文件时退出，确认原主文件仍可读取并通过 HMAC 校验。

### 跨节点身份与配置

`TestIdentityChangesAreImmediateAcrossNodes` 使用三个独立服务进程和隔离 Redis。
节点 A 签发的 token 可在 B/C 使用；A 撤角色、撤权限、改密码或删用户成功后，
原 token 在其他节点的后续访问按当前状态被拒绝。重新授予权限后可按当前角色恢复访问。
这些检查不依赖固定等待来掩盖权限传播延迟。

Auth 后端测试使用三个实例并发创建 18 个用户、角色和权限，检查数据保留。
StateStore 测试覆盖 12 客户端竞争初始化，以及 8 客户端各执行 20 次更新。
Config 测试检查事务冲突、整批拒绝、历史不重复和通知不重复。

`TestStateRefreshRecoversMissedConfigNotification` 没有安装 Pub/Sub 连接，
通过后台刷新恢复已提交的配置变化并触发通知。随后注入旧发布事件，
确认其不能覆盖当前配置。

### 存储故障与取消

隔离 Redis 的断连、恢复、错误回复、身份记录删除、配置记录损坏均有测试。
HTTP 返回 503；gRPC 使用对应业务响应，`resultCode=500`、`errorCode=503`。
错误不返回底层 Redis 回复、内部 key、配置值或 token。

身份记录丢失不能由请求或重启静默重建。恢复精确原记录后，原 token 可以恢复使用。
配置记录损坏时备份失败，不返回缺少服务的 JSON。登录存储失败不计入密码错误限速，
真实错误密码仍按原规则计数。

结果未知的 Redis 提交不会自动重放。配置和身份服务在确认前不会发出成功通知。
真实文件锁阻塞下，Config 的 23 个读写入口取消后保留原磁盘版本、内存和通知状态。
Auth 本地状态访问排队时，取消也能结束等待。

### 加密、快照和成员列表

错误/缺失密钥、HMAC 和密文损坏、逻辑名称不匹配、revision 回退及同版本内容变化均拒绝使用。
HMAC 包含特殊字符和 Unicode 分隔符的序列化回归，旧明文/密文配合 sidecar 的迁移仍可读取。

恢复先校验所有包含的服务，再按服务提交；任何服务采集失败都会让备份失败。
定时备份停止时会取消当前存储请求。成员接口验证三个不同成员，使用隔离测试节点的实际地址。

## 适用范围

- 外部 Redis 的数据丢失仍取决于它的持久化和故障切换设置；本轮没有验证 Redis 断电恢复。
- Linux 测试验证进程中断，不代表设备断电测试；Windows 只验证可编译。
- Naming、Namespace、AI 等其他服务仍使用周期快照，没有改成 Config/Auth 的事务保存方式。
- 全量恢复不是跨服务原子事务；后序提交失败时，先前服务可能已经恢复。
- 显式恢复旧身份备份会恢复旧密码和权限，匹配旧凭据且未过期的 token 可能再次有效。
- 兼容旧无签名快照用于迁移；不能据此声称 HMAC 已禁止任意合法旧格式替换。
- 每个服务目前以整份 JSON 读写，尚未给出大规模配置或高频写入的性能结论。
- 本轮交付为代码和验证；发布版本与实际部署需分别记录。
