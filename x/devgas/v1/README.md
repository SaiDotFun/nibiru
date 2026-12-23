# devgas

Module `x/devgas` is removed. It paid a contract's deployer a share of the gas
fees on transactions that called the contract. The `v2.25.0` upgrade deleted
its fee shares and turned it off.

Only package `types` remains, so transactions in old blocks still decode. No
handler, query service, or CLI serves these messages. The empty `devgas` store
is deleted by the guarded store retirement in `app/upgrades/retirement.go`.
