# Yaw

**Yet Another Watchtower**。Yaw 是独立的 Watchtower 替代品，用于检查运行中容器的镜像 tag，并用新镜像重建符合条件的容器。

Yaw 面向单个 Docker daemon，支持常驻轮询和单次执行。它使用 Docker Engine 中的运行配置重建 `docker run` 容器和 Compose 单副本服务，无需挂载 Compose 项目文件。

## 本地构建与运行

在项目根目录、指向目标 Docker daemon 的 Docker context 下构建镜像。

```sh
docker build -t yaw:dev .
```

下面的本地示例使用仅纳管标签模式，只处理标记了 `com.centurylinklabs.watchtower.enable=true` 的业务容器。本地构建的更新器自身使用 `enable=false`。同一 daemon 上的所有 Yaw 实例共用名为 `yaw-state` 的本地 Docker 卷。

```sh
docker volume create yaw-state
docker run -d --name yaw --restart unless-stopped \
  --label com.centurylinklabs.watchtower.enable=false \
  --mount type=bind,src=/var/run/docker.sock,dst=/var/run/docker.sock \
  --mount type=volume,src=yaw-state,dst=/var/lib/yaw \
  yaw:dev --label-enable
```

用同一个镜像手动检查一轮。如果常驻实例正在扫描，单次模式会报告锁已占用并返回非零退出码。

```sh
docker run --rm \
  --mount type=bind,src=/var/run/docker.sock,dst=/var/run/docker.sock \
  --mount type=volume,src=yaw-state,dst=/var/lib/yaw \
  yaw:dev --run-once --label-enable
```

| 参数或标签 | 行为 |
|---|---|
| `--interval-hours` | 默认 24。正整数小时，常驻模式启动后立即检查一轮。 |
| `--label-enable` | 只纳管标记 `com.centurylinklabs.watchtower.enable=true` 的运行中容器。省略时，未禁用的运行中容器均为候选。 |
| `com.centurylinklabs.watchtower.enable=false` | 跳过此容器。 |
| `com.centurylinklabs.watchtower.monitor-only=true` | 只检查和记录远端镜像变更，保持本地镜像与容器状态。 |
| `--health-timeout` | 等待健康检查通过的时限，默认 `2m`。 |
| `--observation-window` | 容器未配置健康检查时的观察窗口，默认 `10s`。 |

使用 host 网络或自定义 hostname 时，给更新器设置 `YAW_CONTAINER`，值为它的 Docker 容器名。要启用自更新，使用可匿名访问的仓库镜像 tag，并按当前纳管模式设置更新器自身的标签。镜像 tag、容器挂载和运行选项会随更新保留。业务容器更新失败时，查看 JSON 日志再进行人工恢复。

## 开发文档

- [AGENTS.md](AGENTS.md) 提供开发指引和验证命令。
- [PLANS.md](PLANS.md) 记录首版行为、实施顺序和设计决策。
- [TASKS.md](TASKS.md) 跟踪验收结果。
