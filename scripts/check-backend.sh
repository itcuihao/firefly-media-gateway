#!/usr/bin/env bash
set -euo pipefail

version=$1
shift
curl --noproxy '*' --fail --silent --max-time 2 "$@" |
    python3 -c 'import json, sys
try:
    data = json.load(sys.stdin)
except ValueError:
    sys.exit(1)
expected = sys.argv[1]
sys.exit(not (isinstance(data, dict) and data.get("status") == "ok"
              and (not expected or data.get("commit") == expected)))' "$version"
