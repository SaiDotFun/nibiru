---
order: 4
title: "Nibiru EVM | Predictable Contract Addresses"
description: >-
  Deploy a contract to an address that you can compute in advance, with CREATE2
  and the ERC-2470 singleton factory.
---

# Predictable Contract Addresses

{{ $frontmatter.description }}

## How the Address Is Computed

`CREATE2` derives the address from three inputs:

```text
address = last 20 bytes of keccak256(0xff ++ factory ++ salt ++ keccak256(initCode))
```

- `factory`: the contract that executes `CREATE2`, not your account.
- `salt`: 32 bytes that you choose.
- `initCode`: the creation bytecode followed by the ABI-encoded constructor
  arguments. It is not the runtime code that `eth_getCode` returns.

You get the same address on another EVM network only when all three are identical
there. A different compiler version, optimizer setting, metadata hash, or
constructor argument changes `initCode`, and so the address.

## The ERC-2470 Factory

[ERC-2470](https://eips.ethereum.org/EIPS/eip-2470) defines a factory that has
the same address on many networks and that anyone can call:

```solidity
// 0xce0042B868300000d44A59004Da54A005ffdcf9f
function deploy(bytes memory initCode, bytes32 salt)
    external returns (address payable createdContract);
```

Chains started with Nibiru's default EVM genesis, such as a localnet, include it.
A network that started earlier may not, so check the code first:

```bash
FACTORY=0xce0042B868300000d44A59004Da54A005ffdcf9f
cast keccak "$(cast code $FACTORY --rpc-url $RPC_URL)"
# 0xc4d5542b53a8b779595a20a8ddd60e58a6c49d3c3decc2df83ced1c69c8ca807
```

## Predict, Deploy, and Verify

The commands use `cast` and `forge` from [Foundry](https://getfoundry.sh/).

```bash
# initCode = creation bytecode + constructor arguments
ARGS=$(cast abi-encode "constructor(uint256)" 42)
INIT_CODE=$(cast concat-hex "$(forge inspect MyContract bytecode)" "$ARGS")
SALT=$(cast keccak "my-app-v1")

# 1. Predict the address without sending a transaction. cast prints the address,
#    a tab, and the hash of initCode.
PREDICTED_ADDRESS=$(cast create2 --deployer $FACTORY --salt $SALT \
  --init-code $INIT_CODE | cut -f1)
echo $PREDICTED_ADDRESS

# 2. Deploy through the factory.
cast send $FACTORY "deploy(bytes,bytes32)" $INIT_CODE $SALT \
  --rpc-url $RPC_URL --account my-account

# 3. Verify that the predicted address now has code.
cast code $PREDICTED_ADDRESS --rpc-url $RPC_URL
```

## Before You Rely on It

- In the constructor, `msg.sender` is the factory. Pass the owner as a
  constructor argument instead of using `msg.sender`.
- Anyone can deploy your `initCode` with your salt first. The code at the address
  is still yours, but your own transaction then deploys nothing. Do not depend on
  who sends the transaction.
- The factory returns the zero address when deployment fails, and the transaction
  can still succeed. Always do step 3.
- The same address on another network is not proof of the same contract. Check the
  factory and the deployed code there too.

## Related Pages

- [Compiling EVM Smart Contracts](./compile.md)
- [EVM Token Contracts](./token-contracts.md)
