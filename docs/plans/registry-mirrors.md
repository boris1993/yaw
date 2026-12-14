# Docker Hub 镜像站更新检查实施归档

实现与验收已完成。验收跟踪见 [IMAGE-08](../../TASKS.md#启动筛选和镜像)。

Yaw 从现有 Docker Engine 连接读取 daemon 生效的 `registry-mirrors`，按顺序检查 Docker Hub 镜像。部署沿用现有 socket，无需挂载 `daemon.json` 或新增参数。发现更新后，由 Engine 按原仓库和已确认的运行平台摘要拉取。

## 1. 在共用扫描入口发现镜像站

- [x] 在 `cmd/yaw/update.go` 的 `scan` 中，取得扫描锁并完成交接确认后，调用一次现有 Engine 客户端的 `Info`。从扫描 context 派生 5 秒请求时限，读取 `Info.RegistryConfig.Mirrors`，按返回顺序作为本轮解析器的输入。常驻、单次及自更新共用该入口。下一次调用 `scan` 时重新读取。
- [x] 字段缺失或列表为空时使用现有直查路径。`/info` 失败或超时时，本轮记录一次可定位的发现告警，然后继续直查。扫描 context 取消时结束本轮。日志只记录阶段、可用的端点标识和错误原因，避免输出完整 `/info` 响应、认证信息或签名 URL。
- [x] 将本轮解析器传给容器处理流程，保留 `imageRegistry` 接口和现有测试替身。镜像站列表随扫描结束释放。Docker 请求留在扫描层，标签筛选和交接顺序沿用现有流程。

依据：[Docker Engine `/info`](https://docs.docker.com/reference/api/engine/version/v1.57/operations/SystemInfo/)、[镜像站字段](https://docs.docker.com/reference/api/engine/version/v1.57/schemas/RegistryServiceConfig/)、[Moby 端点顺序](https://github.com/moby/moby/blob/master/daemon/pkg/registry/service_v2.go#L10-L41)。

## 2. 实现顺序查询和回退

- [x] 在 `cmd/yaw/registry.go` 中按规范化的 registry 判断是否属于 Docker Hub。`nginx:latest`、`docker.io/library/nginx:latest` 和 `index.docker.io/library/nginx:latest` 都走镜像站列表。其他 registry 直接查询原仓库。由现有引用解析逻辑跳过 digest 或镜像 ID 固定的目标。
- [x] 复用现有单端点匿名 OCI 解析，依次尝试镜像站，最后尝试 Docker Hub。只有取得并校验运行平台的 manifest 与 config 才算成功，立即用其摘要比较本地镜像，即使比较结果是当前版本。连接失败、标签缺失、运行平台不存在或内容校验失败时，尝试下一端点。所有候选失败时沿用 `registry check` 失败路径，继续本轮其他目标。
- [x] 保留每个镜像 1 分钟的总查询时限。开始每次尝试前，将总时限剩余时间除以剩余候选数（包含最后的 Hub），用作该次完整解析的时限。释放该次请求的 context 后再试下一站。外层 context 取消时停止尝试。无镜像站的直查沿用现有总时限。

## 3. 保留端点 URL 和原镜像身份

- [x] 解析 Engine 返回的镜像站 URL，接受具有主机名的 `http` 或 `https` URL，跳过无效条目，并使用可安全记录的原因报告。在 transport 中将 OCI 客户端的内部镜像站标识映射到实际主机及端口，避免客户端改写 token realm 或跳转的协议。保留原镜像的规范化仓库路径和 tag，例如 `library/nginx:latest`。
- [x] 用逐站的 HTTP transport 将镜像站路径前缀加到该站 Registry API 的 `/v2/` 前。对镜像站的初始探测和查询使用配置的协议，HTTPS 按 Yaw 容器的信任配置校验证书。保留 token realm 与 blob 跳转提供的地址。相对跳转按实际请求 URL 解析，避免跳转后的路径重复添加前缀。例如，`https://mirror.example/cache/` 的探测地址是 `https://mirror.example/cache/v2/`，仓库和认证 scope 仍使用 `library/nginx`。
- [x] 解析成功后，用原仓库和选中的平台 manifest 摘要构造固定引用，继续使用现有 Engine `ImagePull` 和 `ImageTag` 流程。`monitor-only` 在记录检查结果后返回。检查或拉取失败时，保留现有的错误处理和旧容器保护。

依据：[go-containerregistry 的请求构造](https://github.com/google/go-containerregistry/blob/v0.21.2/pkg/v1/remote/fetcher.go#L44-L101)、[镜像站探测路径](https://github.com/moby/moby/blob/master/daemon/pkg/registry/auth.go#L163-L176)。

## 4. 添加回归测试

- [x] 用模拟 Engine 验证一轮有多个候选时只请求一次 `/info`，下一轮使用新列表。覆盖空列表、缺失字段、请求失败、超时及父 context 取消。断言 `/info` 失败后仍执行原仓库查询。
- [x] 用本地 OCI 仓库或注入的 HTTP transport 记录请求顺序。覆盖首站成功即停止、首站超时或缺少运行平台后次站成功、所有镜像站失败后 Hub 成功，以及全部失败。覆盖 Docker Hub 简写与显式引用、非 Hub 镜像直查、多架构镜像仅其他平台变化时不触发更新。超时测试使用虚拟时钟或可控 context，避免实等 1 分钟。
- [x] 验证带路径前缀的镜像站、显式 HTTP、HTTPS 不降级、Bearer token scope，以及相对跳转和跨主机 blob 跳转。通过模拟 Engine 断言更新拉取使用原仓库和选中平台的摘要，成功后恢复原 tag，`monitor-only` 不拉取、不改 tag、不重建。

## 5. 验收和归档

- [x] 功能落地后更新 [产品规格](../../SPEC.md) 和中英文 README，说明镜像站适用范围、顺序、回源规则和网络要求。Yaw 容器必须能访问并信任镜像站。
- [x] 从仓库根目录运行 `make check`、`make test-race`、`make coverage`。按[测试指南](../testing.md)运行 `YAW_DOCKER_TEST_CONTEXT=orbstack make verify`，验证现有真实重建流程。
- [x] 在隔离 daemon 上配置两站和临时 OCI 镜像。先从第二站拉取测试 tag 的旧版并启动服务，再发布同一 tag 的新版，让第一站对该 tag 返回失败。用只监控扫描及镜像站请求记录确认查询顺序和更新提示，再运行允许更新的扫描，确认实际拉取及运行镜像对应已检查的平台摘要，原 tag 和服务数据仍可用。只操作本次资源，使用新状态卷。现有 OrbStack 重建通过只能作为重建回归证据。
- [x] 记录命令、环境、结果及未验项，按[验收清单](../../TASKS.md)将 `IMAGE-08` 更新为 `Verified`。

## 验收记录

- 实现提交为 `6e3588b`。`make check`、`make test-race`、`make coverage` 和 `YAW_DOCKER_TEST_CONTEXT=orbstack make verify` 均通过。语句覆盖率为 89.5%，分支覆盖为 350/422（82.94%）。OrbStack 的真实容器重建测试确认端口及数据卷仍可用。
- `TestScanDiscoversMirrorsForEachRound` 和 `TestMirrorDiscoveryDeadlineAndCancellation` 验证发现频率、配置变更、读取异常和取消。`TestRegistryMirrorOrderAndFallback` 验证顺序、运行平台、超时和回源。`TestRegistryMirrorProtocolPrefixAndRedirects` 验证带前缀的端点、协议、token scope 及跳转。
- 隔离验收使用 Ubuntu 24.04 的专用 Docker Engine 29.1.3（linux/amd64）和两站本地 HTTP OCI 仓库。首站对测试 tag 返回 404，次站提供新版。第一次以 `monitor-only` 扫描报告更新，原容器和原 tag 指向未变化。第二次允许更新，Engine 日志确认按 `docker.io/library/yaw-mirror-e2e-fixture@sha256:a591b9624ae84eda4e899bf1e93dc2800e40f62d63afe4d38f67fd5f6dd23e46` 拉取。新版容器和原 tag 指向已检查的镜像，服务可通过 HTTP 读取既有卷数据。脚本以 `IMAGE-08 PASS` 和退出码 0 结束。
- Docker Hub 回源、HTTPS 镜像站和多平台选择使用受控仓库及 HTTP transport 验证。隔离环境实测使用两个 HTTP 站和单个平台的测试镜像。
