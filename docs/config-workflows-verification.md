# 应用配置改动验证记录

验证日期：2026-12-13（Asia/Shanghai）。环境：Linux/amd64、Go 1.27.5。
改动从 `ea39c83bf6f0b01724676c6483f3f32f9b077bea` 开始。

## 首轮本地结果

以下统计对应首轮实现及相关包复测，当时使用官方 SDK v2.3.5。后续 CI 暴露的偶发问题及修正见下一节，不能把本表当作 SDK 升级后的全仓结果。

| 检查 | 实际结果 |
|---|---|
| 全仓 Go race 检查及修正后的相关包复测 | 931 项测试及子用例通过，0 项失败；1 项需二进制的组合测试在这一轮跳过，后续集成已执行 |
| `go vet ./...`，最后修改的包再次检查 | 通过 |
| Linux CLI 构建 | 通过 |
| 修改文件的 gofmt 和 `git diff --check` | 通过 |
| Windows/amd64 CLI 测试程序交叉编译 | 通过；没有在 Windows 主机执行测试 |
| 官方 Nacos SDK 子进程集成 | 5 项通过，6.403 秒 |
| AI API 生命周期集成 | 10 项通过，0.880 秒 |
| 三节点配置与命名集成 | 5 项通过，4.432 秒 |
| 加密配置与应用启动组合流程 | 通过，3.008 秒 |

测试及子用例按 Go JSON 输出中的不同 `Package/Test` 统计，相关包复测取最后结果，
没有把重复运行次数加在一起。四个子进程测试包合计 22 条通过记录，其中包含一个测试辅助入口。

全仓第一次执行时，新增 SDK 测试的 1.5 秒登录超时小于 race 环境下 bcrypt 的实际耗时。
测试已改为 30 秒 SDK 请求超时，并通过真实 SDK 读取探测配置来确认登录就绪。
生产密码散列强度和服务超时没有调整。修正后重新执行 `pkg/server`、`pkg/client`、
`cmd/gonacos`，231 项记录全部通过，分别耗时 74.494、1.129、4.129 秒。

## CI 中发现的问题与修正

- 已有的 5 个 Go 文件没有满足仓库的 gofmt 检查，已重新格式化，没有修改其逻辑。
- 连接身份测试仅读完一个 gRPC 帧便关闭 HTTP 响应，没有保证 TCP 连接被复用。现在读至 EOF，并通过 httptrace 检查实际连接；保留同连接身份一致、不同连接身份隔离的判断，增加主动重连后获得新身份的检查。开启 race、CPU 参数为 1 和 4，共执行 1,000 次通过，耗时 6.954 秒。
- 官方 SDK v2.3.5 在前台请求和后台监听同时进入重连路径时出现状态字段的数据竞争。已升级到发布版 [v2.3.6](https://github.com/nacos-group/nacos-sdk-go/releases/tag/v2.3.6)，包含上游 [状态读取修复 #909](https://github.com/nacos-group/nacos-sdk-go/pull/909) 和 [连接读写修复 #887](https://github.com/nacos-group/nacos-sdk-go/pull/887)。其他依赖版本未变。
- 普通 gRPC 业务接口的认证和权限拒绝改为 Nacos 对应响应类型中的业务错误，认证拒绝使用 errorCode 403；参数错误使用 400。拒绝的请求不会执行业务处理。native 模式、错误 RPC 方法和传输层错误保留原有 gRPC 状态行为。
- SDK 验证继续使用同一个客户端执行前台操作和后台监听，检查拒绝写入后仍可读取、撤销角色后停止读取和通知，以及恢复角色后原有监听继续工作。

协议 authorizer 的 race 测试通过（1.028 秒），普通及 native 权限检查的 race 测试通过（23.662 秒）。官方 SDK 真实网络测试在 race 下连续执行三次，分别耗时 28.67、28.61、28.94 秒，包总耗时 87.286 秒，无数据竞争报告。最新代码也再次通过 Windows/amd64 CLI 测试程序交叉编译，未在 Windows 主机运行。

最新二进制重新执行的官方 SDK 子进程集成通过，耗时 6.462 秒；加密配置与应用启动组合流程通过，耗时 2.923 秒。两包共 7 条通过记录，包含一个测试辅助入口。

仓库的全仓 race、vet、三组原有子进程集成及 Web 构建由 [PR #2 的 GitHub CI](https://github.com/godeps/gonacos/pull/2/checks) 检查。现有 OAuth 凭据没有修改 workflow 的权限，Actions 文件保持不变；新增加密启动组合测试已在本地实际执行，下方保留复现命令。

## 已验证行为

- HTTP 和 gRPC 拒绝匿名业务访问，按命名空间、组和 data ID 检查单项配置权限。
- 只读账号能读取、监听被授权配置，不能发布或访问其他范围；撤销角色后旧连接不再接收通知。
- 修改密码或删除后重建账号，保存并恢复快照后仍拒绝旧令牌；相同身份快照和签名密钥下，令牌可跨实例验证。
- 官方 SDK 的空命名空间表示与显式 `public` 都能收到配置通知；特殊字符不会导致资源或订阅索引碰撞。
- Go 客户端支持并发登录、到期续期和提前失效后的下次调用重新登录；失败写请求不自动重放。
- dotenv、JSON、YAML 环境解析拒绝重复键、非法变量名和不支持的结构，不执行变量替换或 shell 命令。
- CLI 获取或解析失败时不启动应用；正常返回应用退出码，不把继承的配置管理凭据传入应用。
- Unix 按原信号通知应用进程组，并在等待期限后结束剩余后代；测试完成后未留下辅助进程。
- 密文快照中不包含测试配置明文；正确密钥可重启恢复，缺失或错误密钥会拒绝启动且不改原数据。
- 三节点测试使用临时 Redis、临时目录和动态端口，不连接已有 Redis，也不删除已有实例的数据。

## 可复现命令

```bash
go test -race -p=2 -count=1 -timeout=420s ./...
go vet ./...
go build -o /tmp/gonacos-integration ./cmd/gonacos
GONACOS_BINARY=/tmp/gonacos-integration go test -p=2 -count=1 -timeout=180s \
  ./test/sdkcompat ./test/aie2e ./test/cluster ./test/configflow
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/gonacos-windows.test.exe ./cmd/gonacos
```

子进程测试需要显式设置 `GONACOS_BINARY`。完整使用步骤见[应用配置接入](application-config.md)。

## 使用范围

本轮主要面向单实例应用配置管理。快照默认每 30 秒保存，普通写请求没有同步落盘保证；
Redis 事件同步不包含用户、角色和权限，不能据此宣称多节点统一撤权。
快照加密覆盖 Redis 的 snapshot 值与 standalone 数据文件，不覆盖已有历史备份、
HTTP 备份导出或所有 Redis 事件。

`gonacos run` 面向非交互、以前台方式运行的应用；Windows 没有 Unix 的进程组终止保证。
这一轮没有部署长期运行的配置服务，也没有迁移其他项目的实际配置，未发布版本标签。
