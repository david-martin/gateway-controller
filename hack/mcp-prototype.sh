#!/usr/bin/env bash
# Build the pinned runtime and verify controller-published MCP config in Docker.
# Usage: hack/mcp-prototype.sh [output-directory]
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

ai_rev=fd11af173840a58f48f6ece3be8d52ab3f1a0c77
core_rev=de4db9e04ace46ed9e0a6514e296b7554ada73be
ppe_rev=f66eb93f9630440235ba1c2d0ec9ac537935b21a
case "$(docker info --format '{{.Architecture}}')" in
  aarch64|arm64) arch=arm64 ;;
  x86_64|amd64) arch=amd64 ;;
  *) echo 'The fixture needs a Docker amd64 or arm64 daemon.' >&2; exit 1 ;;
esac
tag="praxis-ai-mcp-checkpoint-2:${ai_rev:0:12}"
output=${1:-$(mktemp -d)}
mkdir -p -- "$output/fixture"
output=$(cd -- "$output" && pwd)
container=
backends=
source_dir=
key=$(mktemp)
cleanup() {
  if [[ -n $container ]]; then
    docker rm -f "$container" >/dev/null
  fi
  if [[ -n $backends ]]; then
    docker rm -f "$backends" >/dev/null
  fi
  if [[ -n $source_dir ]]; then
    rm -rf -- "$source_dir"
  fi
  rm -f -- "$key"
}
trap 'cleanup' EXIT

image_format='{{.Os}}/{{.Architecture}} {{index .Config.Labels "org.opencontainers.image.revision"}} {{index .Config.Labels "io.praxis.fixture.core-revision"}} {{index .Config.Labels "io.praxis.fixture.ppe-revision"}}'
expected="linux/$arch $ai_rev $core_rev $ppe_rev"
if [[ "$(docker image inspect --format "$image_format" "$tag" 2>/dev/null)" != "$expected" ]]; then
  source_dir=$(mktemp -d)
  git -C "$source_dir" init -q
  git -C "$source_dir" fetch --depth=1 https://github.com/praxis-proxy/ai.git "$ai_rev"
  git -C "$source_dir" checkout -q --detach "$ai_rev"
  grep -Fq "https://github.com/praxis-proxy/praxis?branch=main#$core_rev" "$source_dir/Cargo.lock"
  grep -Fq "https://github.com/praxis-proxy/policy?rev=$ppe_rev#$ppe_rev" "$source_dir/Cargo.lock"
  docker build --platform "linux/$arch" -t "$tag" -f hack/mcp-prototype.Containerfile \
    --build-arg "AI_REV=$ai_rev" --build-arg "CORE_REV=$core_rev" \
    --build-arg "PPE_REV=$ppe_rev" "$source_dir"
fi
image=$(docker image inspect --format '{{.Id}}' "$tag")
printf 'Platform: linux/%s\nImage: %s\nAI: %s\nCore: %s\nPPE: %s\n' \
  "$arch" "$image" "$ai_rev" "$core_rev" "$ppe_rev" | tee "$output/runtime.txt"

openssl genrsa 2048 > "$key"
openssl rsa -in "$key" -pubout > "$output/fixture/jwt.pem"
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -o "$output/fixture/mcp-fixture" \
  ./pkg/controller/aigateway/testdata/mcp-fixture
MCP_PROTOTYPE_OUTPUT="$output" go test ./pkg/controller/aigateway -run '^TestMCPPrototypeConfig$' -count=1
printf 'Generated configuration: %s\n' "$output"

# The isolated runtime runs as a non-root user. Only public fixture
# artifacts are mounted; the JWT signing key stays on the host.
chmod a+rx "$output/fixture" "$output/fixture/mcp-fixture" "$output"/{default,override}/policies
chmod a+r "$output/fixture/jwt.pem"
chmod a+r "$output"/{default,override}/{config.yaml,policies/it-support_it-support-gateway-mcp.yaml}
backends=$(docker run -d --user 65532:65532 --platform "linux/$arch" --network none \
  -v "$output/fixture:/etc/praxis/fixture:ro" --entrypoint /etc/praxis/fixture/mcp-fixture "$image" serve)

failed=0
for variant in default override; do
  args=(--user 65532:65532 --platform "linux/$arch" --network "container:$backends"
    -v "$output/fixture:/etc/praxis/fixture:ro"
    -v "$output/$variant/policies:/etc/praxis/policies:ro"
    -v "$output/$variant/config.yaml:/etc/praxis/config/config.yaml:ro")
  if ! docker run --rm "${args[@]}" "$image" -t -c /etc/praxis/config/config.yaml; then
    failed=1
    continue
  fi
  printf '%s: native config validated\n' "$variant"
  audience=it-support-gateway
  if [[ $variant == override ]]; then
    audience=it-support-publication
  fi
  # Each cold scenario gets a fresh broker. The warm probe primes its own cache.
  for scenario in invalid deny-knowledge deny-tickets allow-knowledge allow-tickets warm; do
    container=$(docker run -d "${args[@]}" "$image" -c /etc/praxis/config/config.yaml)
    ready=false
    for ((attempt = 0; attempt < 20; attempt++)); do
      if docker exec "$container" wget -qO /dev/null -T 1 'http://[::1]:19902/ready' 2>/dev/null; then
        ready=true
        break
      fi
      if [[ $(docker inspect --format '{{.State.Running}}' "$container") != true ]]; then
        break
      fi
      sleep 0.25
    done
    if [[ $ready != true ]] || ! docker exec -i "$container" \
      /etc/praxis/fixture/mcp-fixture probe "$audience" "$scenario" < "$key"; then
      printf '%s/%s failed\n' "$variant" "$scenario" >&2
      docker logs "$container" >&2
      docker logs "$backends" >&2
      failed=1
    fi
    docker rm -f "$container" >/dev/null
    container=
  done
done
trap - EXIT
cleanup
exit "$failed"
