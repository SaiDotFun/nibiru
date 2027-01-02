# Lexicon: Nibiru

Nibiru is a blockchain node written in Go and Rust. These terms apply to the
whole repository.

## Terms

### Transaction Failure

A result that every node computes in the same way from the block and the chain's
state, such as out of gas. The block that contains the transaction stays valid.

### Machine Failure

A node cannot compute a result because of its own hardware, files or local
settings, while other nodes can.
_Avoid_ failed transaction

_See_ [Keep Machine Failures out of Transaction Results](spec/16-machine-failures.md)
