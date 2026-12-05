#!/usr/bin/env bash
set -euo pipefail

template=$1
site=$2
port=$3
version=$4
script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

if [[ ! -e "$site" && ! -L "$site" ]]; then
    echo "No existing Firefly NGINX site at $site. Skipping host configuration."
    exit 0
fi

if [[ ! -f "$site" || -L "$site" || ! "$port" =~ ^[0-9]{1,5}$ ]]; then
    echo "Invalid Firefly NGINX site or upstream port: $site ($port)" >&2
    exit 1
fi

for domain in firefly.haocit.com firefly.petyu.top; do
    if ! grep -Eq "^[[:space:]]*server_name[[:space:]]+([^;]*[[:space:]])?${domain//./\\.}([[:space:]]|;)" "$site"; then
        echo "Expected Firefly host $domain in $site" >&2
        exit 1
    fi
done

check_vhosts() {
    local domain attempt
    for domain in firefly.haocit.com firefly.petyu.top; do
        for ((attempt = 1; attempt <= 4; attempt++)); do
            if bash "$script_dir/check-backend.sh" "$version" --resolve "$domain:443:127.0.0.1" \
                "https://$domain/api/v1/health"; then
                break
            fi
            if (( attempt == 4 )); then
                echo "NGINX did not serve Firefly commit $version at $domain." >&2
                return 1
            fi
            sleep 1
        done
    done
}

workdir=$(mktemp -d "$(dirname "$site")/.firefly-sync.XXXXXX")
previous="$workdir/previous"
candidate="$workdir/candidate"
installed=false
reload_attempted=false

finish() {
    local status=$?
    if (( status != 0 )) && "$installed"; then
        echo "NGINX update failed. Restoring $site." >&2
        if ! mv -f "$previous" "$site"; then
            echo "Restore failed. Previous configuration is at $previous." >&2
            exit "$status"
        fi
        if "$reload_attempted" && ! systemctl reload nginx; then
            echo "Previous file restored, but reloading it failed." >&2
        fi
    fi
    rm -f -- "$candidate" "$previous"
    rmdir -- "$workdir"
    exit "$status"
}

trap finish EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

cp -p "$site" "$previous"
cp -p "$site" "$candidate"
sed "s/__HOST_PORT__/$port/g" "$template" > "$candidate"
if cmp -s "$site" "$candidate"; then
    check_vhosts
    echo "Firefly NGINX configuration is already current."
    exit 0
fi

installed=true
mv -f "$candidate" "$site"
nginx -t
reload_attempted=true
systemctl reload nginx
check_vhosts
echo "Firefly NGINX configuration reloaded for upstream port $port."
