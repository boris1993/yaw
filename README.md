<div align="center" markdown="1">
    <h1>YAW</h1>
    English | <a href=README_zh.md>简体中文</a><br>
    <b>Yet Another Watchtower</b><br>
    A process for automating Docker container image updates<br>
    <br>

[![Build](https://github.com/boris1993/yaw/actions/workflows/build.yml/badge.svg)](https://github.com/boris1993/yaw/actions/workflows/build.yml)
[![codecov](https://codecov.io/gh/boris1993/yaw/branch/master/graph/badge.svg)](https://codecov.io/gh/boris1993/yaw)
[![latest version](https://img.shields.io/github/tag/boris1993/yaw.svg)](https://github.com/boris1993/yaw/releases)
[![MIT License](https://img.shields.io/github/license/boris1993/yaw.svg)](LICENSE.txt)
[![Pulls from DockerHub](https://img.shields.io/docker/pulls/boris1993/yaw.svg)](https://hub.docker.com/r/boris1993/yaw)    
</div>

## Quick Start

With YAW you can update the running version of your containerized app simply by pushing a new image to the Docker Hub or your own image registry.

YAW will pull down the new image, gracefully shutdown the existing container and restart it with the same options that were used when it was deployed initially.

Simply run YAW with the following command:

```sh
docker run --detach \
  --name yaw \
  --restart unless-stopped \
  --volume /var/run/docker.sock:/var/run/docker.sock \
  --volume yaw-state:/var/lib/yaw \
  boris1993/yaw:latest
```

or with the following `docker-compose.yml`:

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

The `yaw-state` volume stores Yaw's scan lock and self-update state. Use the same volume if you run Yaw again in `--run-once` mode.

To update only selected containers, pass `--label-enable` after the Yaw image name and set `com.centurylinklabs.watchtower.enable=true` on the containers you want Yaw to manage.

## Configurations

### Command-line options

Pass options after the image name in `docker run`, or set `command: ["--interval-hours=6", "--label-enable"]` on the Yaw service in Compose.

| Option | Default | Description |
| --- | --- | --- |
| `--interval-hours` | `24` | Wait this many whole hours after each scan before starting the next one. The minimum is `1` hour. The first scan runs as soon as Yaw is ready. |
| `--run-once` | `false` | Scan application containers once and exit. This mode skips updates to Yaw itself. |
| `--label-enable` | `false` | Manage only running containers with `com.centurylinklabs.watchtower.enable=true`. By default, running containers are eligible unless explicitly disabled. |
| `--health-timeout` | `2m` | Maximum time to wait for a replacement container with a health check to become healthy. |
| `--observation-window` | `10s` | Time a replacement container without a health check must stay running without restarting. |

Both duration options accept positive Go durations such as `30s` or `1m30s`. Pass `--help` to print the available options.

### Container labels

Apply these Watchtower-compatible labels to the containers you want Yaw to check.

| Label | Description |
| --- | --- |
| `com.centurylinklabs.watchtower.enable` | Set to `false` to skip a container. Set to `true` to include it when `--label-enable` is set. |
| `com.centurylinklabs.watchtower.monitor-only` | Set to `true` to report available updates without pulling images or replacing the container. With `--label-enable`, also set the enable label to `true`. |

### Environment variables

Set these on the Yaw container with `docker run --env` or Compose's `environment` field.

| Variable | Default | Description |
| --- | --- | --- |
| `YAW_CONTAINER` | Container hostname | Use Yaw's container name or ID to identify it. Set this if you assign Yaw a custom hostname. |
| `DOCKER_HOST` | `unix:///var/run/docker.sock` | Docker Engine endpoint to connect to. |
| `DOCKER_API_VERSION` | Automatically negotiated | Force a specific Docker Engine API version, disabling version negotiation. |
| `DOCKER_CERT_PATH` | Unset | Directory inside the Yaw container containing `ca.pem`, `cert.pem`, and `key.pem` for a TLS connection to Docker Engine. |
| `DOCKER_TLS_VERIFY` | Unset | Set to `1` to verify the Docker Engine's TLS certificate when using `DOCKER_CERT_PATH`. |

### Docker Hub registry mirrors

Yaw reads the connected Docker Engine's `registry-mirrors` list each scan. For Docker Hub images it checks the mirrors in order and tries Docker Hub directly if none can resolve the running platform's image. Yaw performs these checks anonymously, and the mirrors must be reachable from the Yaw container. For HTTPS mirrors, the container must trust the mirror's certificate. The Docker Engine connection already supplies the list, so no `daemon.json` mount is required.

## License

Yaw is licensed under the [MIT License](LICENSE.txt).
