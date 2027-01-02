# Which Parts of the Cosmos SDK Should Nibiru Own?

**Proposed decision.** Let the Nibiru application choose which modules run
and construct their dependencies explicitly. Keep the SDK implementations
that provide required behavior. Review changes to that behavior separately
from changes to how the application starts.

## What the Application Owns

A *keeper* is the Go object through which a module reads and changes state.
*Wiring* determines which keepers the node builds, which services each can
call, and when each runs. In the [application constructor](../app/app.go),
the Cosmos SDK dependency injection framework, `depinject`, supplies some
keepers. Nibiru [constructs others directly](../app/keepers.go).

Moving construction into the application makes the dependencies visible
in one place. It also makes Nibiru responsible for each default and each
registration that the framework supplied. A successful build tells us that
the types fit. It tells us little about the order in which the node updates
validator rewards.

## A Worked Example With Staking

A *hook* lets another module react to a staking event. The SDK function
[`InvokeSetStakingHooks`](../lib/cosmos-sdk/x/staking/module.go) sorts
module names when the application supplies no hook order. For distribution
and slashing, this puts distribution first.

The [explicit constructor prototype][keepers] passes the distribution hook
first and the slashing hook second. This preserves the order in which the
modules account for rewards and penalties. Reversing the arguments would
still compile. A test that only sends coins would miss the changed order.

Hook order and block order are separate. The [application configuration](../app/app_config.go)
also places distribution before slashing at the start of a block. A reviewer
needs to check both registrations.

## How to Classify a Change

- **Move construction.** Keep the same stores, authorities, account permissions,
  blocked addresses, routes, and execution order. Replace each implicit
  registration with a visible one.
- **Remove unused code.** Identify the oldest state a supported node can open.
  A migration that fresh genesis skips may still run on that state. Check
  callers in test applications, exported Go APIs, and command-line clients.
- **Choose who maintains a library.** Remove an unused dependency. For a used
  one, prefer a pinned upstream release unless Nibiru needs local changes.
  For an in-tree copy, record its source revision, license, local differences,
  and who reviews upstream fixes. Count the code Nibiru must maintain.
- **Change a service.** Removing a callable message or a committed store needs
  a compatibility decision. Follow [module retirement](./12-module-retirement.md)
  for a service that ends. A historical transaction may still need its
  [protobuf type](./07-protobuf-state-breaks.md) after execution ends.

## How to Check Equivalence

Run both binaries with identical genesis, keys, block times, and transactions.
Compare [the wiring report][wiring], including codec registrations, module
order, and the exported genesis digest. Compare the application hash, the
commitment to state after each block, at every height. Include a restart.

The [staking test][staking] exercises delegation, reward withdrawal, downtime,
and double signing. Add a case for each changed path that those blocks miss.
Check transaction results and events too. Two nodes can store the same bytes
and serve different clients. Explain each difference before replacing any
reference output. An intended behavior change belongs in its own review.

[keepers]: https://github.com/SaiDotFun/nibiru/blob/598068037c3b017aec2a9bd9bfb41ace0cd4d537/app/keepers_sdk.go
[wiring]: https://github.com/SaiDotFun/nibiru/blob/598068037c3b017aec2a9bd9bfb41ace0cd4d537/app/wiring_test.go
[staking]: https://github.com/SaiDotFun/nibiru/blob/598068037c3b017aec2a9bd9bfb41ace0cd4d537/app/sdk_wiring_apphash_test.go
