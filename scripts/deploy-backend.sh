#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
version=$(git rev-parse --short HEAD)
tag=${1:-latest}
compose=(docker compose -f docker-compose.prod.yml)
image="firefly-media-gateway:build-$version"
rollback_image=firefly-media-gateway:rollback
previous_container=$("${compose[@]}" ps --quiet media-gateway)
previous_binding=
if [[ -n "$previous_container" ]]; then
    previous_image=$(docker inspect --format '{{.Image}}' "$previous_container")
    previous_binding=$(docker port "$previous_container" 8080/tcp)
    previous_binding=${previous_binding%%$'\n'*}
    docker image tag "$previous_image" "$rollback_image"
fi

docker build --build-arg "VERSION=$version" -t "$image" .
docker run --rm --network none --entrypoint /bin/sh "$image" -ec '
    ffmpeg -nostdin -v error -f lavfi -i "testsrc2=size=160x96:rate=8" -t 1 -c:v libwebp_anim -y /tmp/check.webp
    test -s /tmp/check.webp
    ffprobe -version >/dev/null
'

wait_for_backend() {
    local expected_version=$1 check_port=$2 attempt
    for ((attempt = 1; attempt <= 15; attempt++)); do
        if bash scripts/check-backend.sh "$expected_version" "http://127.0.0.1:$check_port/api/v1/health"; then
            return 0
        fi
        sleep 2
    done
    return 1
}

rollback() {
    local status=$?
    if (( status != 0 )) && [[ -n "$previous_binding" ]]; then
        echo "Deployment failed. Restoring the previous Firefly image and port." >&2
        if ! FIREFLY_IMAGE="$rollback_image" HOST_BIND_IP="${previous_binding%:*}" \
            HOST_PORT="${previous_binding##*:}" "${compose[@]}" up -d ||
            ! wait_for_backend "" "${previous_binding##*:}"; then
            echo "Automatic application rollback failed. Previous image: $rollback_image." >&2
        fi
    fi
    exit "$status"
}

trap rollback EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
export FIREFLY_IMAGE="$image"
"${compose[@]}" up -d

binding=$("${compose[@]}" port media-gateway 8080)
binding=${binding%%$'\n'*}
port=${binding##*:}
if [[ ! "$port" =~ ^[0-9]{1,5}$ ]]; then
    echo "Could not determine the published port for media-gateway: $binding" >&2
    exit 1
fi

if ! wait_for_backend "$version" "$port"; then
    "${compose[@]}" logs --tail 30 media-gateway
    echo "Firefly health check failed on port $port." >&2
    exit 1
fi
bash scripts/sync-nginx.sh deploy/nginx/firefly-media.conf.template \
    /etc/nginx/conf.d/firefly-media.conf "$port" "$version"
trap - EXIT INT TERM
if ! docker image tag "$image" "firefly-media-gateway:$tag" ||
    ! docker image tag "$image" firefly-media-gateway:latest; then
    echo "Deployment is healthy, but updating the release image tags failed." >&2
    exit 1
fi
if ! docker image prune -f; then
    echo "Deployment is healthy, but unused image cleanup failed." >&2
fi
echo "Firefly $version is healthy on port $port."
