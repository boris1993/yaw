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

```

The `yaw-state` volume stores Yaw's scan lock and self-update state. Use the same volume if you run Yaw again in `--run-once` mode.

To update only selected containers, pass `--label-enable` after the Yaw image name and set `com.centurylinklabs.watchtower.enable=true` on the containers you want Yaw to manage.

## License

Yaw is licensed under the [MIT License](LICENSE.txt).
