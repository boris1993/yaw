#!/bin/sh
# Test image only. Keep the candidate at a deterministic barrier until the
# driver has checked contention and selected how this handoff should finish.
set -eu
echo "candidate waiting"
while [ ! -s /tmp/scenario ]; do sleep 0.1; done
case "$(cat /tmp/scenario)" in
  success) exec /real-yaw "$@" ;;
  exit-after-grant)
    # The driver supplies the full Engine ID (the hostname is abbreviated).
    cd /var/lib/yaw
    cp /tmp/candidate-id .ready
    mv .ready "ready-$YAW_HANDOFF_TOKEN"
    until grep -Fq '"Phase":"Granted"' handoff.json; do sleep 0.1; done
    grep -Fq "\"Token\":\"$YAW_HANDOFF_TOKEN\"" handoff.json
    grep -Fq "\"To\":\"$(cat /tmp/candidate-id)\"" handoff.json
    exit 42 ;;
  *) exit 2 ;;
esac
