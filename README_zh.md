<div align="center" markdown="1">
    <h1>YAW</h1>
    <a href=README.md>English</a> | 简体中文<br>
    <b>Yet Another Watchtower</b><br>
    自动更新 Docker 容器镜像<br>
    <br>

[![构建](https://github.com/boris1993/yaw/actions/workflows/build.yml/badge.svg)](https://github.com/boris1993/yaw/actions/workflows/build.yml)
[![测试覆盖率](https://codecov.io/gh/boris1993/yaw/branch/master/graph/badge.svg)](https://codecov.io/gh/boris1993/yaw)
[![最新版本](https://img.shields.io/github/tag/boris1993/yaw.svg)](https://github.com/boris1993/yaw/releases)
[![MIT 许可证](https://img.shields.io/github/license/boris1993/yaw.svg)](LICENSE.txt)
[![Docker Hub 拉取次数](https://img.shields.io/docker/pulls/boris1993/yaw.svg)](https://hub.docker.com/r/boris1993/yaw)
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

```

`yaw-state` 卷用于保存 YAW 的扫描锁和自更新状态。以 `--run-once` 模式再次运行 YAW 时，请挂载同一个卷。

如果只想更新指定的容器，请在 YAW 镜像名称后加上 `--label-enable`，并为要管理的容器设置 `com.centurylinklabs.watchtower.enable=true` 标签。

## 许可证

YAW 采用 [MIT 许可证](LICENSE.txt)。
