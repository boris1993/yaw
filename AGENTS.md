# Yaw 代理开发指引

## 开始工作

- 阅读 [README.md](README.md) 了解项目和当前状态。涉及产品行为、跨模块实现或自更新交接时，先读取 [PLANS.md](PLANS.md) 的首版规格与现有决策。
- 从 [TASKS.md](TASKS.md) 找到对应任务和依赖。实现时更新计划中的相关发现与决策。验收通过后在清单勾选，并记录实际命令及结果。
- Go 入口在 `cmd/yaw`，以 Go 1.26 或更高版本构建。Docker 与 OrbStack 的运行示例见 [README.md](README.md)。

## 构建和测试

从项目根目录运行 `go test ./...`、`go vet ./...` 和 `gofmt -l cmd/yaw`。Docker 构建命令为 `docker build -t yaw:dev .`，在 OrbStack context 下使用专用验收目标。

默认测试覆盖纯逻辑和 Docker API 请求，无需启动 daemon。真实容器重建测试可用 `YAW_DOCKER_TEST_CONTEXT=orbstack go test -run '^TestDockerReplacement' -v ./cmd/yaw` 运行。测试使用本次创建的 HTTP 容器和卷，验证更新后能继续提供原有数据。

从项目根目录运行 `go run ./tools/branchcov/main.go` 可复现 CI 的分支覆盖率检查。检查在临时副本中运行，无需 Docker。覆盖率低于 80% 时，命令列出未覆盖分支并返回非零退出码。

## 实现约束

- 在触碰旧容器前完成镜像准备、配置校验和目标重新确认。验证从本地读取的运行配置时，尤其检查匿名卷、共享命名空间和会自动删除的容器。确认无法保留关键运行配置及原有挂载时直接跳过。
- 保持标签筛选、镜像解析、Engine 重建、调度和自更新交接各自的职责清晰。单次与常驻模式共用业务扫描流程。
- 原始容器配置可能包含凭据。日志和测试输出使用标识、阶段及错误原因，避免输出配置全文或认证信息。
- 使用专门的镜像、容器和卷进行 OrbStack 验收。记录镜像平台、执行命令与结果。清点已验证和未验证的验收项。
