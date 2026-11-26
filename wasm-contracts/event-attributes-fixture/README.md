# Wasm Event Attribute Fixture

This contract emits duplicate attributes through the CosmWasm response types and emits the same event through `nibiru_std::events`. The test starts a local validator, uploads the fixture and the existing Reflect contract, and checks the committed events, the event index, and the events delivered to Reflect's `reply` entry point. An empty value before a later duplicate must still fail validation.

From the repository root, build the node and the fixture with the MVP Wasm toolchain:

```sh
just build
rustup target add --toolchain 1.86.0 wasm32-unknown-unknown
RUSTFLAGS='-C target-cpu=mvp' cargo +1.86.0 build --locked --release \
  --target wasm32-unknown-unknown -p event-attributes-fixture
bun x --bun --package binaryen@116.0.0 wasm-opt \
  target/wasm32-unknown-unknown/release/event_attributes_fixture.wasm \
  -o /tmp/event_attributes_fixture.wasm -Os --signext-lowering --mvp-features
```

Run the test and save the receipts, reply results, and indexed events:

```sh
python3 wasm-contracts/event-attributes-fixture/dogfood.py \
  --node-bin build/nibiru \
  --child /tmp/event_attributes_fixture.wasm \
  --out /tmp/event-attributes-evidence.json
```

To compare gas against another node build, repeat the test with the same optimized fixture and a different output path. Compare `tx_result.gas_used` for the corresponding direct and nested transactions in the two files.
