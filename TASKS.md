# Yaw 验收清单

[产品规格](SPEC.md)定义预期行为，[测试指南](docs/testing.md)说明验证环境。下表中的「归档」指[首版实测记录](docs/plans/v1.md#验收记录)，测试名可在 [Go 测试](cmd/yaw) 中定位。每行最后一列给出证据或还缺的证据。

- Pending 待实施，Implemented 已有实现但证据不完整，Verified 已在指定层级验证，Blocked 受外部条件阻碍，Failed 验证失败。
- 编号稳定，新增行为用新编号。单元、模拟 Engine、真实进程、真实 Docker 的证据分别记录。未执行的环境不推定通过。
- 修改状态时附测试名或对应提交的运行链接，把执行详情放在 PR 或 CI。

## 启动、筛选和镜像

| 编号 | 条件与动作 | 预期结果及禁止副作用 | 状态 | 验证层级与证据 |
|---|---|---|---|---|
| CLI-01 | 按示例构建并启动镜像 | socket 和本地状态卷可用，不需要 Compose 项目文件 | Verified | OrbStack，归档、[运行示例](README_zh.md) |
| CLI-02 | 启动常驻进程且 Engine 就绪 | 立即开始首轮，不先等待轮询间隔 | Verified | 模拟，TestUpdaterStartup |
| CLI-10 | 启动时 Engine 暂不可用后恢复 | 等待期间不扫描，恢复后执行首轮 | Implemented | 模拟，TestUpdaterStopsWaitingWhenDockerIsUnavailable 覆盖取消，缺连续恢复 |
| CLI-03 | 设置轮询间隔 | 默认 24 小时，最小 1 小时，拒绝非整数、非正数和溢出 | Verified | 单元，TestFlagsUseWholeHours |
| CLI-04 | 单次执行正常扫描 | 只扫描一轮并正常退出，不进入调度 | Verified | 模拟，TestUpdaterStartup；OrbStack，归档 |
| CLI-05 | 单次扫描发生业务失败 | 返回 1，不报告成功 | Verified | OrbStack，归档中 unhealthy 场景 |
| CLI-06 | 启动时身份或状态卷不符 | 拒绝启动，不扫描 | Verified | 模拟，TestUpdaterStartup |
| FILTER-01 | 默认和仅标签模式扫描运行中容器 | 默认包含无标签容器，显式禁用始终跳过，仅标签模式只选启用者 | Verified | 模拟，TestScanOnlyQueriesRegistryForSelectedContainers |
| FILTER-02 | 扫描暂停容器 | 不查询远端或改变状态 | Verified | 模拟，TestScanOnlyQueriesRegistryForSelectedContainers |
| FILTER-03 | 扫描停止容器 | 不启动或更新 | Implemented | 单元，TestRunningExcludesPausedAndRestarting，缺扫描层断言 |
| FILTER-04 | 扫描重启中的容器 | 不干预重启 | Implemented | 单元，同 FILTER-03，缺扫描层断言 |
| FILTER-05 | 只监控目标发现远端更新 | 报告更新，不拉取、不改本地 tag、容器 ID 或运行镜像 | Verified | 模拟，TestScanContinuesAfterPullFailureWithoutChangingMonitorOnlyContainer；OrbStack，归档 |
| FILTER-06 | 只监控目标查询失败 | 报告无法判断，不拉取或更新 | Implemented | 需模拟只监控查询失败并检查日志和请求 |
| IMAGE-01 | 解析简写、带端口仓库、digest、镜像 ID 及无效引用 | 只跟踪合法 tag，不把无效引用视为固定引用 | Verified | 单元，TestImageTagTracksOnlyValidTags |
| IMAGE-02 | 扫描 digest 或 ID 固定目标 | 跳过且不查询远端 | Implemented | 模拟，FILTER-01 覆盖 digest，缺 ID 的扫描请求断言 |
| IMAGE-03 | 从匿名多平台仓库解析运行平台 | 取得指定平台 manifest，不拿索引作比较 | Verified | 内存 OCI，TestRegistryResolvesTheRequestedPlatform |
| IMAGE-04 | 同一 tag 在运行平台变更 | 拉取确认过的内容，更新后仍跟踪原 tag | Verified | OrbStack，归档；模拟，TestReplaceWithVerifiedDataVolume |
| IMAGE-05 | 只有其他平台变更 | 不拉取、不重建 | Implemented | 模拟，TestProcessChecksImageBeforeMutatingDocker，缺变更其他平台的仓库实测 |
| IMAGE-06 | 仓库只发布其他 tag | 当前目标保持不变 | Implemented | 需内存仓库多 tag 扫描测试 |
| IMAGE-07 | 更换镜像解析实现 | 扫描通过 imageRegistry 调用匿名解析器，可替换认证实现，不依赖私有凭据 | Verified | 接口及模拟，registry.go、TestScanOnlyQueriesRegistryForSelectedContainers |
| IMAGE-08 | 通过 Engine 发现 Docker Hub 镜像站 | 每轮读取一次，按序检查运行平台，全部失败后回源，更新按原仓库和已确认的摘要拉取 | Verified | 模拟 Engine、本地 OCI、隔离 Docker Engine 29.1.3，见[验收记录](docs/plans/registry-mirrors.md#验收记录) |

## 重建、健康与故障

| 编号 | 条件与动作 | 预期结果及禁止副作用 | 状态 | 验证层级与证据 |
|---|---|---|---|---|
| REPLACE-01 | 独立 HTTP 容器更换镜像 | 保留命令、环境、端口、重启策略、原卷及数据，不复用旧容器 | Verified | OrbStack，TestDockerReplacementPreservesDataAndPublishedPort、归档 |
| REPLACE-02 | 独立容器使用自定义网络和绑定挂载 | 仍接入原网络且绑定路径和权限不变 | Implemented | 需 OrbStack 比较网络、挂载及可读性 |
| REPLACE-03 | 更新 Compose 单副本，仅挂 socket 和状态卷 | Compose 仍识别服务，卷及标签不丢失 | Verified | OrbStack，归档 |
| REPLACE-04 | 原卷为匿名卷 | 重用原卷，禁止复制覆盖数据 | Verified | 单元，TestPreserveVolumesDoesNotCopyIntoAnonymousVolume；Docker，REPLACE-01 |
| REPLACE-05 | 关键挂载或配置无法复用、自动删除或多副本 | 准备阶段拒绝，不停止旧容器 | Verified | 单元，TestPrepareRejectsConfigurationItCannotReconstruct、TestPrepareRejectsAnAutoRemovingContainerOrAnExtraReplica；模拟，TestProcessChecksImageBeforeMutatingDocker |
| REPLACE-06 | 共享网络、IPC、PID、UTS 或卷 | 识别依赖并拒绝重建，不破坏其他容器 | Verified | 单元，TestPrepareRejectsSharedContainerNamespaces |
| REPLACE-07 | 扫描后目标被替换 | 只移除未启动的临时容器，不停止旧 ID 或误操作新目标 | Verified | 模拟，TestReplaceLeavesOldContainerUntouchedIfNameMoved |
| HEALTH-01 | 新容器从 starting 变为 healthy | 等待健康，不提前成功 | Verified | 模拟，TestValidateReplacement |
| HEALTH-02 | 新容器 unhealthy | 报告失败，保留现场，不自动回滚 | Verified | 模拟，TestReplaceLeavesAnUnhealthyContainerForInspection；OrbStack，归档 |
| HEALTH-03 | 首次或后续状态请求阻塞 | 截止时取消请求，不阻塞后续候选 | Verified | 模拟，TestScanContinuesAfterHealthQueryTimesOut |
| HEALTH-04 | 无健康检查，持续运行 | 等满观察窗口，缺失状态、查询到期或父上下文取消不能当作成功 | Verified | 模拟，TestValidateReplacement |
| HEALTH-05 | 观察期内退出 | 报告失败，不当作健康 | Implemented | 需模拟运行中途退出 |
| HEALTH-06 | 观察期内重启 | 即使重新运行也报告失败 | Implemented | 需模拟 RestartCount 增长 |
| FAILURE-01 | 查询仓库失败 | 返回检查错误，不拉取或重建 | Verified | 模拟，TestProcessChecksImageBeforeMutatingDocker |
| FAILURE-02 | 拉取失败 | 保留旧容器并处理后续目标，不清理数据 | Verified | 模拟，TestScanContinuesAfterPullFailureWithoutChangingMonitorOnlyContainer |
| FAILURE-03 | 创建、验卷、停止、删除、改名或启动失败 | 在相应阶段停止该目标的变更，不误删卷、镜像或回滚 | Verified | 模拟，TestReplaceWithVerifiedDataVolume 的各阶段请求序列 |
| FAILURE-04 | 重建或启动失败后仍有目标 | 记录阶段和可用标识，继续本轮，不自动回滚 | Implemented | 缺各失败阶段的整轮日志和下一个目标断言 |
| FAILURE-05 | 清单中的目标消失或检查失败 | 跳过消失项，报告其他检查失败，不中断后续目标 | Verified | 模拟，TestScanContinuesWhenContainerInventoryChanges |
| LOG-01 | 开始扫描或拉取待更新镜像 | 在请求容器清单前记录扫描开始，在请求拉取前记录更新开始 | Verified | 模拟，TestScanContinuesWhenContainerInventoryChanges、TestScanContinuesAfterPullFailureWithoutChangingMonitorOnlyContainer |

## 扫描互斥与自更新

| 编号 | 条件与动作 | 预期结果及禁止副作用 | 状态 | 验证层级与证据 |
|---|---|---|---|---|
| LOCK-01 | 两个常驻进程同时争锁 | 只有一个进入业务扫描 | Verified | 进程，TestScanProcessesShareLock 的 two persistent scanners |
| LOCK-02 | 常驻持锁时启动单次任务 | 记录锁忙并返回 1，不发起业务扫描 | Verified | 进程，TestScanProcessesShareLock 的 one-shot refuses contention；[隔离实测][e2e] |
| LOCK-03 | 单次持锁时常驻扫描 | 跳过该轮，不退出，释放后后续轮可扫描 | Verified | 进程，TestScanProcessesShareLock 的 persistent retries after one-shot |
| LOCK-04 | 持锁进程正常退出 | 新进程取得锁，不永久阻塞 | Verified | 进程，TestScanProcessesShareLock 的正常释放和重新获取 |
| LOCK-05 | 持锁进程被强制终止 | 后续进程可扫描，不依赖清理回调 | Verified | 进程，TestScanProcessesShareLock 的 kernel releases lock on crash |
| HANDOFF-01 | 候选无法启动 | 旧实例先检查自身再继续业务，候选不接管 | Verified | 模拟，TestScanContinuesWhenSelfUpdateCannotStart |
| HANDOFF-02 | 候选运行但始终不就绪 | 超时后停用候选，旧实例继续本轮，不授权 | Verified | 模拟，TestScanContinuesAfterCandidateReadinessTimeout；[新版隔离实测](docs/plans/self-update-recovery.md#验收记录) 的 timeout |
| HANDOFF-03 | 授权后候选在接管前退出 | 授权到期后旧版自动恢复，旧版已停止时其他实例可扫描，过期候选不得接管 | Verified | 模拟，TestExpiredHandoffDoesNotBlockAnotherUpdater；[新版隔离实测](docs/plans/self-update-recovery.md#验收记录) 的 exit-after-grant |
| HANDOFF-04 | 授权期间启动单次任务 | 不抢占、不清退旧实例，合法候选可接管 | Verified | 模拟，TestSelfUpdateTransfersScanOwnership |
| HANDOFF-05 | 失败候选再次启动 | 没有有效授权不得开始业务扫描 | Verified | 模拟，TestCandidateStartupRequiresValidHandoff 的过期授权重启及无授权等待 |
| HANDOFF-06 | 候选就绪且接管成功 | 就绪前旧版存活，接管后新版独占扫描，旧版退场 | Verified | 模拟，TestSelfUpdateTransfersScanOwnership；OrbStack，归档 |
| HANDOFF-07 | 常驻自身被禁用、未入选或只监控 | 遵守筛选规则，不触发自更新 | Implemented | 缺各模式下自身操作断言 |
| HANDOFF-08 | 单次模式遇到更新器 | 仅处理业务目标，不更新自己或其他更新器 | Implemented | FILTER-01 覆盖其他实例，缺自身入选场景 |
| HANDOFF-09 | 成功和失败交接期间并发单次扫描 | 单次返回 1，不能成为第二执行者 | Verified | [新版隔离实测](docs/plans/self-update-recovery.md#验收记录)，success、timeout、exit-after-grant 的锁忙退出码及扫描日志 |
| LOCK-06 | 容器共享真实命名卷，持锁进程退出 | 竞争者受阻，退出后可恢复，数据不变 | Verified | [隔离 Docker][e2e]，crash 的退出码 1、137、0 及原端口、原卷和 HTTP 数据 |
| HANDOFF-10 | 真实候选迟到或授权后退出 | 旧版在授权前继续，授权后到期可恢复，不重复更新 | Verified | [新版隔离实测](docs/plans/self-update-recovery.md#验收记录)，timeout 和 exit-after-grant，验证实际更新者及原业务 ID |
| HANDOFF-11 | 显式状态与合法转换 | 拒绝非法转换 | Verified | TestDurableTransferDecisions |
| HANDOFF-12 | 可靠持久化 | 原子写入并同步，损坏时拒绝变更 | Verified | TestUnreadableTransferStopsRecovery、TestDurableTransferDecisions |
| HANDOFF-13 | 准备候选 | 创建前记录意图，按标签找回候选 | Verified | TestInterruptedPreparationFindsOnlyMatchingCandidate |
| HANDOFF-14 | 旧实例授权 | 保留原名及策略，放锁等待 | Verified | TestSelfUpdateTransfersScanOwnership |
| HANDOFF-15 | 候选接管 | 持锁复核并提交唯一接管点 | Verified | TestClaimIsIrreversibleAcrossRestarts |
| HANDOFF-16 | 超时撤销 | 旧实例恢复业务扫描，迟到候选无权接管 | Verified | TestExpiredHandoffDoesNotBlockAnotherUpdater、TestExpiredGrantWithoutRunningOwner |
| HANDOFF-17 | 幂等收尾 | 重试不误动第三方容器 | Verified | TestUnverifiedPreviousOwnerCannotBeRemoved、TestSelfUpdateTransfersScanOwnership |
| HANDOFF-18 | 中断恢复 | 重启后依据记录和 Docker 状态继续 | Verified | TestRecoveryAfterOwnerProcessKilled、TestRevokedOwnerRestartsBeforeBusinessScan |
| HANDOFF-19 | 交接日志 | 记录阶段及身份，隐藏令牌 | Verified | TestHandoffLogsExcludeToken |
| HANDOFF-20 | 故障注入 | 进程中断、竞争与连续交接 | Verified | TestRecoveryAfterOwnerProcessKilled、TestSelfUpdateTransfersScanOwnership |
| HANDOFF-21 | 隔离 Docker 验收 | 授权后退出由旧实例自动恢复 | Verified | [隔离 Docker 实测](docs/plans/self-update-recovery.md#验收记录) |
| HANDOFF-22 | 规格与归档 | 记录结果与剩余限制 | Verified | [执行计划及验收记录](docs/plans/self-update-recovery.md) |

## 工程交付

| 编号 | 条件与动作 | 预期结果及禁止副作用 | 状态 | 验证层级与证据 |
|---|---|---|---|---|
| CLI-07 | 本地及发布流程检查分支覆盖 | 低于 80% 失败，保持原统计范围 | Verified | [故障注入][negative]，移除故障后完整验证恢复通过；首版归档有原始正反例 |
| CLI-08 | 验收真实镜像 | 记录环境、平台、命令、结果和缺口，不披露配置 | Verified | 首版归档，后续按[测试指南](docs/testing.md)执行 |
| CLI-09 | 普通 PR 提交代码 | 运行 yaw-verify，但不发布 | Verified | [GitHub PR 验证][check] |
| CLI-11 | PR 只改文档 | 仍报告 yaw-verify，不发布 | Verified | [纯文档 PR 检查](https://github.com/boris1993/yaw/actions/runs/48776857904/job/149954843189) |
| CLI-12 | Dependabot 提交 PR | 仅在相同提交验证通过后允许自动合并 | Verified | [PR #8](https://github.com/boris1993/yaw/pull/8) 的[验证与自动合并任务](https://github.com/boris1993/yaw/actions/runs/48778131183) |
| CLI-13 | 启用 master 必需检查 | 失败检查阻止合并，保留原有约束 | Verified | [master 规则](https://github.com/boris1993/yaw/settings/rules/29278623)已启用，[PR #9](https://github.com/boris1993/yaw/pull/9) 的 [yaw-verify 失败](https://github.com/boris1993/yaw/actions/runs/48781370564/job/149970387764)时标为 Required，不能直接合并 |
| CLI-14 | master 和新版本双仓库发布 | 共享验证与 Codecov，两个仓库的平台和标签符合触发规则 | Implemented | [验收步骤](docs/testing.md#双仓库构建和版本发布)，待真实 Actions、Codecov 和双仓库清单 |
| CLI-15 | Copilot 双语发行说明 | 第一父版本范围，失败告警并保存草稿，重试保留人工编辑 | Implemented | [离线测试及待验项](docs/plans/release-automation.md)，待真实 Copilot 和 Release 运行 |

[check]: https://github.com/boris1993/yaw/actions/runs/48775892504/job/149951548451
[e2e]: https://github.com/boris1993/yaw/actions/runs/48775025857/job/149948585459
[negative]: https://github.com/boris1993/yaw/actions/runs/48775025857/job/149948585987
