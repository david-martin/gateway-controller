#!/usr/bin/env bash
# Render checkpoint 1 and start each config without external network access.
# The pinned GHCR image must be pullable for linux/amd64.
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

image=ghcr.io/praxis-proxy/ai@sha256:b480b63c39d1818ca126c33e4454d9fd50ca128042487454e0c9343c39bdb995
output=${1:-$(mktemp -d)}
mkdir -p -- "$output/fixture"
output=$(cd -- "$output" && pwd)
container=
cleanup() {
  if [[ -n $container ]]; then
    docker rm -f "$container" >/dev/null
  fi
}
trap cleanup EXIT

openssl genrsa 2048 | openssl rsa -pubout > "$output/fixture/jwt.pem"
MCP_PROTOTYPE_OUTPUT="$output" go test ./pkg/controller/aigateway -run '^TestMCPPrototypeConfig$' -count=1
printf 'Generated configuration: %s\n' "$output"

for variant in default override; do
  args=(--platform linux/amd64 --network none
    -e MCP_PROTOTYPE_EXCHANGE_SECRET=exchange-fixture
    -v "$output/fixture:/etc/praxis/fixture:ro"
    -v "$output/$variant/policies:/etc/praxis/policies:ro"
    -v "$output/$variant/config.yaml:/etc/praxis/config/config.yaml:ro")
  docker run --rm "${args[@]}" "$image" -t -c /etc/praxis/config/config.yaml
  container=$(docker run -d "${args[@]}" "$image" -c /etc/praxis/config/config.yaml)
  ready=false
  for ((attempt = 0; attempt < 20; attempt++)); do
    if docker exec "$container" wget -qO /dev/null -T 1 'http://[::1]:19902/ready'; then
      ready=true
      break
    fi
    if [[ $(docker inspect --format '{{.State.Running}}' "$container") != true ]]; then
      break
    fi
    sleep 0.25
  done
  if [[ $ready != true ]]; then
    docker logs "$container" >&2
    exit 1
  fi
  printf '%s: native config validated, runtime started, readiness responded\n' "$variant"
  cleanup
  container=
done
