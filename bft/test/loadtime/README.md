# loadtime

`payload` defines the transaction payload that the e2e runner
(`bft/test/e2e/runner/load.go`) sends: a timestamp plus the load settings, so
latency can be measured from the blocks.

The `load` and `report` tools were removed. The QA method in
`bft/docs/qa/method.md` runs the upstream CometBFT `report` tool with
`go run`.
