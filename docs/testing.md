# 测试与验收

从仓库根目录用 Go 1.26 或更高版本和 Make 执行。验收按[任务编号](../TASKS.md)记录，明确环境与缺口。

## 无需 Docker 的检查

- `make check` 检查 Go 格式、模块完整性、vet 和普通测试。格式检查不改文件。
- `make test-race` 禁用测试缓存，生成 `coverage.txt` 语句覆盖报告。
- `make coverage` 启动 `go run ./tools/branchcov/main.go`。它在临时副本插桩，清空 Docker context，检查 cmd/yaw 的分支覆盖率。阈值由工具定义，统计口径见[首版归档](plans/v1.md#验证与验收)。
- 模拟 Engine 测试断言实际 API 调用及禁止的副作用。进程测试使用临时状态目录、独立进程、文件锁和显式同步，验证调度、正常退出及强制终止。交接超时通过 Go 虚拟时钟推进。

## 真实 Docker 重建

```sh
YAW_DOCKER_TEST_CONTEXT=orbstack make test-integration
YAW_DOCKER_TEST_CONTEXT=orbstack make verify
```

仅使用明确指定的本地 Unix socket。测试创建一次性 HTTP 容器和数据卷，切换本地镜像后验证端口、卷身份、运行配置及 HTTP 数据，清理本次测试资源。缺失 context、找不到目标用例或跳过均不算验收通过。完整验证先做静态检查、竞态和分支覆盖率检查，再跑真实重建。

## 隔离端到端验收

在 GitHub Actions 中手动运行 E2E 工作流，使用全新的 GitHub 托管 Linux Runner。在可销毁的独占 Linux 主机上也可显式执行 `YAW_E2E_ISOLATED=1 make test-e2e`。要求默认本地 Docker socket、空容器及卷列表，以及 Bash、Git、jq、curl 和 GNU date。每次使用新环境，执行后销毁主机。使用回环地址上的临时仓库和固定名状态卷，禁止复用已有同名卷。正式 Docker Hub 无需登录。故障镜像只供测试，不能发布。用 TestRecoveryAfterOwnerProcessKilled 验证准备、授权和提交接管三个阶段的进程终止，结合模拟 Engine 核对恢复后的扫描者。

测试按场景创建专用 HTTP 服务，在旧实例启动前移动本地同名 tag。候选镜像中的临时入口等待测试驱动发令，成功路径执行原 Yaw 二进制，超时路径不发布就绪，授权后退出路径发布就绪并在核对 Granted 后退出。此时单次任务须返回 1，旧实例在一分钟授权到期后自动恢复，保留原名、ID 和重启策略，独立完成业务更新。崩溃路径在持锁时强制结束旧进程。脚本不改变产品超时和协议，逐例清理本次创建的容器与卷。

对照 LOCK 和 HANDOFF 编号检查扫描执行者、单次退出码、超时、授权到期后的恢复及业务数据。记录提交、Engine 版本、平台、命令、结果及未验证场景。不要上传完整 inspect、状态文件、交接令牌或认证信息。

## 合并门禁

PR 的验证任务仅使用只读权限。在同仓库的 Dependabot PR 上，验证成功后才调用独立的自动合并工作流。合并时校验提交 SHA，专用令牌从 Dependabot secrets 提供，不传给测试代码。

先验证普通、文档和 Dependabot PR 都能报告 `yaw-verify`。用临时分支分别注入格式错误、失败测试和分支覆盖不足，恢复后确认检查转绿。核对 master 上已有规则和保护，在保留原约束的前提下加入 GitHub Actions 来源的同名必需检查。用实际 Dependabot PR 检查自动合并会等待成功，保留各次运行链接。未取得证据时保留未完成状态。

## 如何复核一次交付

在 PR 的 Checks 中打开 `yaw-verify`，核对当前提交、分支覆盖率、真实重建测试的 PASS 和本地镜像构建结果。纯文档 PR 也执行这项检查。切勿将跳过的自动合并任务当作 Dependabot 验收证据。

合并代码变更后，在构建工作流中核对合并提交、再次验证结果、镜像标签和双平台清单。手动验收交接时，记录 E2E 工作流链接，逐项核对 `crash`、`success`、`timeout`、`exit-after-grant` 的退出码与数据断言。首轮示例见[隔离容器验收](https://github.com/boris1993/yaw/actions/runs/48775025857/job/149948585459)和[三类故障注入](https://github.com/boris1993/yaw/actions/runs/48775025857/job/149948585987)。

## 双仓库构建和版本发布

在根目录运行 `python3 -B -m unittest discover -s .github/scripts -v`。用例在临时 Git 仓库验证首版、轻量和附注标签、第一父提交范围，用模拟调用验证双语说明、降级和草稿重试。无需 Copilot 或发布凭据。对三个工作流运行 `actionlint`。1.7.12 尚未识别 [GitHub 官方的 copilot-requests 权限](https://docs.github.com/en/copilot/how-tos/copilot-cli/use-copilot-cli-in-actions)，遇到该诊断时核对权限只授予 notes，再单独检查其他诊断。

- master 的代码或构建配置变更触发 build，纯文档变更不触发。手动构建仅允许 master。核对 Codecov 和两个仓库的 `dev`、七位短 SHA。PR 仍只运行原有检查。
- 新建无前导零的三段数字版本标签触发 release。核对版本号、`latest`、短 SHA，确认 `dev` 未被版本任务修改。两个入口共用测试、覆盖率和构建步骤。推送失败时检查两个仓库，可能已有部分标签写入。
- 对每个标签分别运行 `docker buildx imagetools inspect boris1993/yaw:<tag>` 和 `docker buildx imagetools inspect ghcr.io/boris1993/yaw:<tag>`，核对清单摘要及 linux/amd64、linux/arm64。加 `--format '{{json .Image}}'` 核对 OCI 来源与提交。首次发布检查 GHCR Package 可见性和匿名拉取。已有同名 Package 需允许本仓库写入。
- 比对上一个第一父历史版本与当前版本，检查英文、简体中文、拉取命令和变更链接。首版链接指向该标签的提交历史。Copilot 使用个人仓库所有者的额度。检查生成内容是否有遗漏或错误，尤其是升级操作。输入按文件筛选、过滤敏感行并截断，不能替代提交前的保密检查。
- 如果生成失败，在 Actions Summary 打开草稿。恢复额度后在该次运行中重新运行 notes 及其下游 publish，避免重推镜像。自动重试只发布正文校验、标题、作者和附件检查均通过的自动草稿。人工修改的草稿应手动完成发布。旧版本全量重跑仍会重建版本和 SHA 标签，检测到更高版本标签时跳过 `latest`。
