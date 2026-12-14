#!/usr/bin/env bash
# Runs only on a disposable Linux Docker host. No real deployment may share it.
set -euo pipefail

fail() { echo "E2E: $*" >&2; exit 1; }
[[ ${YAW_E2E_ISOLATED:-} == 1 && $(uname -s) == Linux ]] ||
  fail "requires YAW_E2E_ISOLATED=1 on a disposable Linux host"
[[ -z ${DOCKER_HOST:-} && -z ${DOCKER_CONTEXT:-} && $(docker context show) == default ]] ||
  fail "requires the local default Docker context"
[[ $(docker context inspect default --format '{{.Endpoints.docker.Host}}') == unix:///var/run/docker.sock ]] ||
  fail "unexpected Docker socket"
containers=$(docker ps -aq)
volumes=$(docker volume ls -q)
[[ -z "$containers" && -z "$volumes" ]] || fail "daemon must have no containers or volumes"
for tag in base candidate web; do
  if docker image inspect "yaw-e2e:$tag" >/dev/null 2>&1; then fail "test image already exists"; fi
done

echo "commit=$(git rev-parse HEAD) engine=$(docker version --format '{{.Server.Version}} {{.Server.Os}}/{{.Server.Arch}}')"
run_id="yaw-$$-$RANDOM"
owner="io.yaw.e2e=$run_id"
enable="com.centurylinklabs.watchtower.enable=true"
state=/var/lib/yaw
socket=/var/run/docker.sock
cleanup_case() {
  local ids vol
  ids=$(docker ps -aq --filter "label=$owner" --filter "label=io.yaw.case")
  if [[ -n "$ids" ]]; then
    # IDs come only from the exact per-run label.
    docker rm -fv $ids >/dev/null
  fi
  for vol in yaw-state yaw-e2e-data; do
    if [[ $(docker volume inspect --format '{{index .Labels "io.yaw.e2e"}}' "$vol" 2>/dev/null) == "$run_id" ]]; then
      docker volume rm "$vol" >/dev/null
    fi
  done
}
cleanup() {
  local status=$? id
  set +e
  if (( status != 0 )); then
    for id in $(docker ps -aq --filter "label=$owner" --filter label=io.yaw.updater); do
      docker inspect -f '{{.Id}} {{.State.Status}} {{.State.ExitCode}}' "$id"
      docker logs "$id" 2>&1 | jq -Rc 'fromjson? | {msg, reason, result, failed, error}' |
        sed -E 's/[a-f0-9]{32,}/[id]/g' | tail -15
    done
  fi
  cleanup_case
  if [[ -n ${registry_id:-} ]]; then docker rm -fv "$registry_id" >/dev/null; fi
}
trap cleanup EXIT

# Poll for specific external state with a deadline, not a fixed startup delay.
await() {
  local deadline=$((SECONDS + $1))
  shift
  until "$@"; do
    (( SECONDS < deadline )) || fail "timeout waiting for $1 in ${scenario:-setup}"
    sleep 0.25
  done
}
logged() { docker logs "$1" 2>&1 | grep -F "$2" >/dev/null; }
scan_finished() {
  docker logs "$1" 2>&1 | jq -Rse --argjson failed "$2" '
    any(split("\n")[] | fromjson?; .msg == "scan finished" and .failed == $failed)' >/dev/null
}
stopped() { [[ $(docker inspect -f '{{.State.Status}}' "$1") == exited ]]; }
candidate_waiting() {
  candidate=$(docker ps -q --no-trunc --filter "label=$owner" --filter label=io.yaw.handoff)
  [[ -n "$candidate" ]] && logged "$candidate" "candidate waiting"
}
check_exit() {
  await 20 stopped "$1"
  local rc
  rc=$(docker inspect --format '{{.State.ExitCode}}' "$1")
  echo "$scenario $1 exit=$rc"
  [[ "$rc" == "$2" ]] || fail "unexpected exit, expected $2"
}
updated_web() {
  docker logs "$1" 2>&1 | jq -Rse --arg target "$web" '
    [split("\n")[] | fromjson? | select(.msg == "update complete" and .container_id == $target)] | length == 1' >/dev/null
}
one_shot() {
  local id name="yaw-once-$RANDOM"
  id=$(docker run -d "${common[@]}" --name "$name" -e "YAW_CONTAINER=$name" yaw-e2e:base --label-enable --run-once --observation-window=1s)
  check_exit "$id" "$1"
  if [[ "$1" == 1 ]]; then
    logged "$id" "another scan owns" || fail "single scan did not report contention"
    if logged "$id" "scan started"; then fail "second scanner entered"; fi
  else
    scan_finished "$id" 0 || fail "single scan failed"
    updated_web "$id" || fail "recovery scan did not update the original service exactly once"
  fi
}

docker build --provenance=false -t yaw-e2e:base .
docker build --provenance=false -t yaw-e2e:candidate tools/e2e
registry_id=$(docker run -d --label "$owner" -p 127.0.0.1::5000 registry:2)
registry=$(docker port "$registry_id" 5000/tcp)
[[ "$registry" =~ ^127\.0\.0\.1:[0-9]+$ ]] || fail "registry must be loopback only"
await 30 curl -fsS "http://$registry/v2/"
updater="$registry/yaw:current"
service="$registry/web:current"
docker pull busybox:1.37 >/dev/null
docker build --provenance=false -t yaw-e2e:web - <<'DOCKER'
FROM busybox:1.37
LABEL io.yaw.e2e.revision="2"
DOCKER
publish_local() {
  [[ "$2" == "$registry/"* ]] || fail "unexpected registry"
  docker tag "$1" "$2"
  docker push "$2" >/dev/null
}
for scenario in crash success timeout exit-after-grant; do
  echo "Starting $scenario"
  for vol in yaw-state yaw-e2e-data; do
    docker volume create --label "$owner" "$vol" >/dev/null
    [[ $(docker volume inspect -f '{{index .Labels "io.yaw.e2e"}}' "$vol") == "$run_id" ]] ||
      fail "volume ownership mismatch"
  done
  labels=(--label "$owner" --label "io.yaw.case=$scenario")
  common=("${labels[@]}" --network host -v "$socket:$socket" -v "yaw-state:$state")
  publish_local busybox:1.37 "$service"
  web=$(docker run -d "${labels[@]}" --label "$enable" --name yaw-web -v yaw-e2e-data:/data \
    -p 127.0.0.1::8080 "$service" httpd -f -p 8080 -h /data)
  docker exec yaw-web sh -c 'echo preserved > /data/state'
  endpoint=$(docker port yaw-web 8080/tcp)
  publish_local yaw-e2e:base "$updater"
  policy=unless-stopped
  if [[ "$scenario" == exit-after-grant || "$scenario" == crash ]]; then policy=no; fi
  old=$(docker create "${common[@]}" --name yaw -e YAW_CONTAINER=yaw --restart "$policy" --label "$enable" \
    "$updater" --label-enable --observation-window=1s)
  # The old container keeps its image ID while both registry tags move.
  publish_local yaw-e2e:candidate "$updater"
  publish_local yaw-e2e:web "$service"
  docker start "$old" >/dev/null
  await 50 candidate_waiting
  one_shot 1
  [[ $(docker inspect -f '{{.Id}}' yaw-web) == "$web" ]] || fail "web changed before handoff"

  case "$scenario" in
    crash)
      docker kill "$old" >/dev/null
      check_exit "$old" 137
      one_shot 0 ;;
    timeout)
      # The wrapper stays unready until Yaw's real one-minute deadline.
      await 90 scan_finished "$old" 1
      logged "$old" "deadline exceeded" || fail "missing readiness timeout"
      [[ $(docker inspect -f '{{.Id}}' yaw) == "$old" ]] || fail "old updater lost its name"
      [[ $(docker inspect -f '{{.State.Running}} {{.HostConfig.RestartPolicy.Name}}' "$candidate") == "false no" ]] ||
        fail "failed candidate can restart"
      updated_web "$old" || fail "old updater did not finish business update" ;;
    success|exit-after-grant)
      docker exec "$candidate" sh -c 'printf %s "$1" >/tmp/candidate-id; echo "$2" >/tmp/mode; mv /tmp/mode /tmp/scenario' sh "$candidate" "$scenario"
      if [[ "$scenario" == success ]]; then
        await 50 scan_finished "$candidate" 0
        logged "$candidate" "self-update handoff accepted" || fail "no handoff"
        updated_web "$candidate" || fail "new updater did not update web"
        [[ $(docker inspect -f '{{.Id}} {{.HostConfig.RestartPolicy.Name}}' yaw) == "$candidate unless-stopped" ]] ||
          fail "wrong active updater or restart policy"
        if docker container inspect "$old" >/dev/null 2>&1; then fail "old updater remained"; fi
      else
        check_exit "$candidate" 42
        check_exit "$old" 0
        one_shot 1
        [[ $(docker inspect -f '{{.Id}}' yaw-web) == "$web" ]] || fail "web changed before grant expired"
        # Inspect only the expiration instant, never print the grant or token.
        until_at=$(docker run --rm "${labels[@]}" -v "yaw-state:$state:ro" busybox:1.37 \
          sed -n 's/.*"Until":"\([^"]*\)".*/\1/p' "$state/handoff.json")
        remaining=$(( $(date -d "$until_at" +%s) - $(date +%s) + 1 ))
        (( remaining > 0 && remaining <= 62 )) || fail "unexpected grant deadline"
        sleep "$remaining"
        one_shot 0
      fi ;;
  esac
  [[ $(docker inspect -f '{{.Id}}' yaw-web) != "$web" ]] || fail "web was not replaced"
  [[ $(docker inspect -f '{{.Image}}' yaw-web) == "$(docker image inspect -f '{{.Id}}' yaw-e2e:web)" ]] ||
    fail "unexpected web image"
  [[ $(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/data"}}{{.Name}}{{end}}{{end}}' yaw-web) == yaw-e2e-data ]] ||
    fail "web lost its data volume"
  [[ $(docker port yaw-web 8080/tcp) == "$endpoint" ]] || fail "web lost its port"
  [[ $(curl -fsS --max-time 5 "http://$endpoint/state") == preserved ]] || fail "web lost its data"
  echo "PASS $scenario, original port, volume and HTTP data preserved"
  cleanup_case
done
