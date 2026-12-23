#!/usr/bin/env bash
# Run from the repo root with a stopped nibiru-localnet-0 home and free
# default ports. Each interval starts from its own copy of the same state.
# Example: RUNS=5 bash contrib/scripts/bench-localnet.sh /tmp/test-home 250 100 50
# Pass "demand" as an interval for blocks on demand, with a 100 ms idle interval.
set -euo pipefail
home=${1:?pass a stopped localnet home}
shift
[[ $(jq -r .chain_id "$home/config/genesis.json") == nibiru-localnet-0 ]] || exit 1
if (($# == 0)); then set -- 1000 250 100 50 25 10 0; fi
packages=(x/tokenfactory/cli app/wasmext/wasm_cli_test x/gosdk evm/jsonrpc x/nutil/localnet x/sudo/cli)
work=$(mktemp -d)
node=
stop() {
  if [[ -n $node ]]; then
    kill -TERM "$node" 2>/dev/null || true
    wait "$node" || true
    node=
  fi
}
trap 'stop; rm -rf "$work"' EXIT
for i in "${!packages[@]}"; do
  go test -c -o "$work/$i.test" "./${packages[i]}"
done
height() {
  curl -fsS --max-time 3 http://localhost:26657/status | jq -er '.result.sync_info.latest_block_height'
}
ready() {
  curl -fs --max-time 2 http://localhost:8545 -H 'Content-Type: application/json' \
    -d '{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}' | jq -e '.result != null and .result != "0x0"' >/dev/null
}
failed=0
echo 'interval_ms,run,elapsed_ms,blocks,status'
for ms in "$@"; do
  mode_args=()
  if [[ $ms == demand ]]; then
    mode_args=(--consensus.on_demand_blocks --consensus.create_empty_blocks_interval=100ms)
  elif [[ $ms =~ ^[0-9]+$ ]]; then
    export NIBIRU_CONSENSUS_TIMEOUT_COMMIT=${ms}ms NIBID_CONSENSUS_TIMEOUT_COMMIT=${ms}ms
  else
    exit 1
  fi
  for port in 26657 8545 9090; do
    if (echo >/dev/tcp/localhost/"$port") 2>/dev/null; then
      echo "Localnet port $port already in use" >&2
      exit 1
    fi
  done
  export NIBIRU_LOCALNET_HOME="$work/home"
  cp -a "$home" "$NIBIRU_LOCALNET_HOME"
  "${BINARY:-nibiru}" start --home "$NIBIRU_LOCALNET_HOME" --pruning nothing --log_level error \
    ${mode_args[@]+"${mode_args[@]}"} >"$work/node.log" 2>&1 &
  node=$!
  for ((n=0; n<120; n++)); do
    if ! kill -0 "$node" || ((n == 119)); then cat "$work/node.log" >&2; exit 1; fi
    if ready && height >/dev/null; then break; fi
    sleep 0.5
  done
  for ((run=1; run<=${RUNS:-5}; run++)); do
    start=$(height)
    t=$EPOCHREALTIME
    pids=()
    for i in "${!packages[@]}"; do
      (cd "${packages[i]}" && exec "$work/$i.test" -test.v -test.timeout=2m) >"$work/$i.log" 2>&1 &
      pids+=("$!")
    done
    status=pass
    for i in "${!pids[@]}"; do
      if ! wait "${pids[i]}" || grep -aq -- '--- SKIP:' "$work/$i.log"; then
        status=fail
        failed=1
        cat "$work/$i.log" >&2
      fi
    done
    elapsed=$(awk -v start="$t" -v end="$EPOCHREALTIME" 'BEGIN {printf "%.0f", (end-start)*1000}')
    echo "$ms,$run,$elapsed,$(($(height)-start)),$status"
  done
  stop
  rm -rf "$NIBIRU_LOCALNET_HOME"
done
exit "$failed"
