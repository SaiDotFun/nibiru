#!/usr/bin/env bash
# Start the disposable single-validator node for a GitHub Actions job.
set -euo pipefail

just localnet-fast --no-build --log-level error >log-localnet.txt 2>&1 &
pid=$!
deadline=$((SECONDS + 90))
while (( SECONDS < deadline )) && kill -0 "$pid" 2>/dev/null; do
  if curl -fs --max-time 2 http://127.0.0.1:8545 \
      -H 'Content-Type: application/json' \
      -d '{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}' |
      jq -e '.result | strings | test("^0x[1-9a-f][0-9a-f]*$")' >/dev/null; then
    echo "Localnet ready after ${SECONDS}s"
    exit 0
  fi
  sleep 0.25
done
if ! kill -0 "$pid" 2>/dev/null; then
  status=0
  wait "$pid" || status=$?
  echo "Localnet exited during startup after ${SECONDS}s (status $status)" >&2
  # Setup can print key material. Only include recognizable error messages.
  grep -Ei '^(Error:|error: Recipe|Failed to |[^ ]+: command not found)' log-localnet.txt | tail -5 >&2 || true
  exit 1
fi
echo "Localnet failed to produce a queryable EVM block within 90s" >&2
exit 1
