# 应用配置改动验证记录

验证日期：2026-12-13（Asia/Shanghai）。环境：Linux/amd64、Go 1.27.5。
改动从 `ea39c83bf6f0b01724676c6483f3f32f9b077bea` 开始。

## 结果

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
