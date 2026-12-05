#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
version=$(git rev-parse --short HEAD)
tag=${1:-latest}
compose=(docker compose -f docker-compose.prod.yml)

docker build --build-arg "VERSION=$version" \
    -t "firefly-media-gateway:$tag" -t firefly-media-gateway:latest .
"${compose[@]}" up -d

binding=$("${compose[@]}" port media-gateway 8080)
binding=${binding%%$'\n'*}
port=${binding##*:}
if [[ ! "$port" =~ ^[0-9]{1,5}$ ]]; then
    echo "Could not determine the published port for media-gateway: $binding" >&2
    exit 1
fi

for ((attempt = 1; attempt <= 15; attempt++)); do
    if curl --fail --silent --max-time 2 --output /dev/null "http://127.0.0.1:$port/api/v1/health"; then
        bash scripts/sync-nginx.sh deploy/nginx/firefly-media.conf.template \
            /etc/nginx/conf.d/firefly-media.conf "$port"
        docker image prune -f
        echo "Firefly $version is healthy on port $port."
        exit 0
    fi
    sleep 2
done

"${compose[@]}" logs --tail 30 media-gateway
echo "Firefly health check failed on port $port." >&2
exit 1
