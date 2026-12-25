# x-epochs

This contract holds epoch schedules and advances them on a host-delivered
`{"begin_block":{}}` sudo message. It uses the block time and height from
CosmWasm's environment. At the first block at or after a deadline, each
due schedule advances once and uses that block as the new epoch start.

The host instantiates the contract with the current Go keeper records.
Timestamps are signed Unix nanoseconds and durations are signed
nanoseconds. Integer fields use decimal JSON strings. The contract preserves
the imported start heights and timestamps. On a fresh chain the host applies
the existing Go genesis defaults before importing the records.

The sudo response contains transitions in ascending identifier order. A
transition contains the ended epoch, if any, and the new epoch. The Go
adapter can use the response to emit the original protobuf events and call
the inflation hook in the existing event order. The contract writes all due
schedules before returning. The current inflation hook takes its epoch as
an argument and does not read the epochs keeper. Any future callback that
needs the pre-transition state would need an explicit interface for it.

The live Go hook, genesis import, and protobuf query routes still need a
host adapter. The contract has no transaction execute entry point.
