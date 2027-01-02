#!/bin/sh
set -eu
cd "$(dirname "$0")/../../.."
project=control-blooddesk-$$

compose() {
    docker compose -p "$project" -f compose.yaml -f tests/compose/blooddesk/compose.yaml "$@"
}
cleanup() {
    compose down --volumes --remove-orphans
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' HUP TERM

compose build worker
for mode in webrtc relay; do
    CONTROL_RELAY_ONLY=false
    if [ "$mode" = relay ]; then CONTROL_RELAY_ONLY=true; fi
    export CONTROL_RELAY_ONLY
    if ! compose up -d --wait --wait-timeout 90 viewer; then
        compose logs worker viewer
        exit 1
    fi
    address=$(compose port viewer 18080)
    compose exec -T viewer cat link | node tests/compose/blooddesk/viewer.mjs "$address"
    compose exec -T worker control --api http://127.0.0.1:7331 call '' node.describe '{"view":"full"}' |
        node -e '
            const { connections } = JSON.parse(require("node:fs").readFileSync(0));
            require("node:assert/strict").deepEqual(Object.values(connections), [process.argv[1]]);
        ' "$mode"
    echo "BloodDesk video, click and keyboard passed over Control $mode"
    if [ "$mode" = webrtc ]; then cleanup; fi
done
