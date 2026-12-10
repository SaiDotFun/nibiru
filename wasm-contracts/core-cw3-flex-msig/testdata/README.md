# Mainnet CW3 State Fixtures

These are the raw Wasm state models for the UD Ops and Treasury CW3 contracts at Cataclysm height 51777083. Both report CW2 contract name `crates.io:cw3-flex-multisig` and version `1.0.1`.

| Contract | Address | Proposals | Ballots |
| --- | --- | ---: | ---: |
| UD Ops | `nibi1w9q7wmyfgu30lnhezfd496dae49p6t4jxxu4sun98sz4hmu42drqjvrpyu` | 89 | 179 |
| Treasury | `nibi1l8dxzwz9d4peazcqjclnkj2mhvtj7mpnkqx85mg0ndrlhwrnh7gskkzg0v` | 255 | 670 |

Capture each page with command `nibiru q wasm contract-state all ADDRESS --height 51777083 --limit 100 --node https://rpc.nibiru.fi:443 --chain-id cataclysm-1 --output json`. Follow field `pagination.next_key` with flag `--page-key` until it is empty. Combine the pages into one object with a `models` array, preserving every hex key and base64 value, and compress with command `gzip -n`. Older heights may require an archive endpoint.
