<div align="center" markdown="1">
    <h1>YAW</h1>
    <a href=README.md>English</a> | 简体中文<br>
    <b>Yet Another Watchtower</b><br>
    自动更新 Docker 容器镜像<br>
    <br>

[![构建](https://github.com/boris1993/yaw/actions/workflows/release.yml/badge.svg)](https://github.com/boris1993/yaw/actions/workflows/release.yml)
[![测试覆盖率](https://codecov.io/gh/boris1993/yaw/branch/master/graph/badge.svg)](https://codecov.io/gh/boris1993/yaw)
[![最新版本](https://img.shields.io/github/tag/boris1993/yaw.svg)](https://github.com/boris1993/yaw/releases)
[![MIT 许可证](https://img.shields.io/github/license/boris1993/yaw.svg)](LICENSE.txt)

[![Docker Hub 拉取次数](https://img.shields.io/docker/pulls/boris1993/yaw.svg)](https://hub.docker.com/r/boris1993/yaw)
[![Docker 镜像体积](https://img.shields.io/docker/image-size/boris1993/yaw)](https://hub.docker.com/r/boris1993/yaw)
</div>

## 快速开始

把新镜像推送到 Docker Hub 或你自己的镜像仓库，就可以通过 YAW 更新正在运行的容器应用。

YAW 会拉取新镜像，正常停止现有容器，再沿用原来的部署配置重建并启动容器。

用以下命令启动 YAW。

```sh
docker run --detach \
  --name yaw \
  --restart unless-stopped \
  --volume /var/run/docker.sock:/var/run/docker.sock \
  --volume yaw-state:/var/lib/yaw \
  boris1993/yaw:latest
```

也可以使用以下 `docker-compose.yml`。

```yaml
services:
  yaw:
    image: boris1993/yaw:latest
    container_name: yaw
    restart: unless-stopped
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - yaw-state:/var/lib/yaw

volumes:
  yaw-state:
    name: yaw-state
```

`yaw-state` 卷用于保存 YAW 的扫描锁和自更新状态。以 `--run-once` 模式再次运行 YAW 时，请挂载同一个卷。

如果只想更新指定的容器，请在 YAW 镜像名称后加上 `--label-enable`，并为要管理的容器设置 `com.centurylinklabs.watchtower.enable=true` 标签。

## 配置

### 命令行参数

使用 `docker run` 时，把参数放在镜像名称后面。使用 Compose 时，可以在 YAW 服务中设置 `command: ["--interval-hours=6", "--label-enable"]`。

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `--interval-hours` | `24` | 每轮扫描结束后等待指定小时数再开始下一轮。只接受整数，最小为 `1` 小时。YAW 就绪后立即开始首轮扫描。 |
| `--run-once` | `false` | 扫描一轮业务容器后退出。该模式跳过 YAW 自身的更新。 |
| `--label-enable` | `false` | 仅管理带有 `com.centurylinklabs.watchtower.enable=true` 标签且正在运行的容器。默认情况下，正在运行的容器无需显式启用，标记为禁用的容器会被跳过。 |
| `--health-timeout` | `2m` | 配置了健康检查的新容器达到健康状态的最长等待时间。 |
| `--observation-window` | `10s` | 未配置健康检查的新容器必须持续运行且无重启的观察时长。 |

两个时长参数均接受 Go 时长格式的正值，如 `30s` 或 `1m30s`。传入 `--help` 可查看可用参数。

### 容器标签

将以下兼容 Watchtower 的标签设置在需要 YAW 检查的容器上。

| 标签 | 说明 |
| --- | --- |
| `com.centurylinklabs.watchtower.enable` | 设为 `false` 可跳过该容器。启用 `--label-enable` 后，只有设为 `true` 的容器才会纳入管理。 |
| `com.centurylinklabs.watchtower.monitor-only` | 设为 `true` 后，仅报告可用更新，不拉取镜像或重建容器。启用 `--label-enable` 后，还需将启用标签设为 `true`。 |

### 环境变量

通过 `docker run --env` 或 Compose 的 `environment` 字段为 YAW 容器设置以下变量。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `YAW_CONTAINER` | 容器主机名 | 用 YAW 的容器名称或 ID 识别自身。为 YAW 自定义主机名时，请设置此变量。 |
| `DOCKER_HOST` | `unix:///var/run/docker.sock` | 要连接的 Docker Engine 地址。 |
| `DOCKER_API_VERSION` | 自动协商 | 强制使用指定的 Docker Engine API 版本，并关闭版本协商。 |
| `DOCKER_CERT_PATH` | 未设置 | YAW 容器内存放 `ca.pem`、`cert.pem` 和 `key.pem` 的目录，用于通过 TLS 连接 Docker Engine。 |
| `DOCKER_TLS_VERIFY` | 未设置 | 使用 `DOCKER_CERT_PATH` 时设为 `1`，可验证 Docker Engine 的 TLS 证书。 |

## 许可证

YAW 采用 [MIT 许可证](LICENSE.txt)。

## 捐助

如果这个小工具帮到了你的话，可不可以

<a href="https://www.buymeacoffee.com/boris1993" target="_blank"><img src="https://cdn.buymeacoffee.com/buttons/v2/default-yellow.png" alt="Buy Me a Coffee" style="height: 60px !important;width: 217px !important;" ></a>
