# CosmoGuard v6.2.0

The Nibiru proxy accepts the same named subscription parameters as the node.
It also recognizes block trace timeouts when an operator enables cooldowns.
This release needs no chain upgrade. The node must already support the RPC
methods that clients use.

## Client Compatibility

[Indexed transaction and event search](https://github.com/SaiDotFun/nibiru/pull/2968)
and [structured event results](https://github.com/SaiDotFun/nibiru/pull/2974)
run on the node. The proxy forwards allowed requests and responses. It does
not build an index or grant access to methods excluded by the RPC rules.

[Structured subscriptions](https://github.com/SaiDotFun/nibiru/pull/3013)
and [slim notifications](https://github.com/SaiDotFun/nibiru/pull/3015)
let clients use live filters and request smaller payloads.
The [in-tree proxy](https://github.com/SaiDotFun/nibiru/pull/3035) preserves
named filters and slim mode alongside positional and legacy query forms.
It shares a stream across clients with the same key and returns each client's
request ID on acknowledgment. Reuse the original parameters to unsubscribe.
[Equivalent query spellings](https://github.com/SaiDotFun/nibiru/issues/3261)
can still produce distinct keys.

## Cache and Limiter Behavior

The [failure policy](https://github.com/SaiDotFun/nibiru/pull/3036) lets
operators cache execution reverts for the rule TTL. Use the broader
`node-config` class only with matching upstream gas limits. A cooldown
suppresses retries for the same key, including [wrapped block trace
timeouts](https://github.com/SaiDotFun/nibiru/pull/3196). An immediate
batch retry can precede the marker. Leave both features off when migrating
existing rules. Evaluate them separately against the [configuration
reference](../CONFIG.md) and measured upstream behavior.

The clustered limiter checks the batch deadline before writing shared state.
This avoids a late write when the caller has already fallen back and the
timer callback has yet to run. During fallback, allow for one local rate
per replica in addition to the shared rate.

## Moving From v3.0.0

```text
v3 rules -> optional syntax conversion -> v6 rules
Sentinel -> manual replacement        -> cache.cluster
```

Work on a copy. Remove the Redis settings and configure Olric discovery,
the pod IP, and the encryption key manually. The command
`cosmoguard migrate-config` only rewrites legacy node and rule syntax.
With the deployment environment populated, run
`cosmoguard validate -config v6.yml` on each rendered file.

[Upstream changes](https://github.com/voluzi/cosmoguard/compare/v3.0.0...v6.1.2)
replace Redis with embedded Olric in v4. Review rule order, default actions,
trusted proxy hops, and per-protocol limits after conversion. The
[v6 storage engine](upgrade-v6.md) bounds response storage separately from
limiter and replay state. In v6.1.2 the protocols share response budgets.
Leave memory for the Go heap, connections, transfers, and request buffers.
A storage cap alone cannot bound RSS.

Use a distinct discovery service and key per chain and node class. Start
with cold caches. Monitor upstream load, latency, errors, limiter fallback,
evictions, RSS, and membership before replacing the next member. During
mixed versions Redis and Olric count requests separately. To roll back,
restore the previous image and policy together with the retained Sentinel
service. Recheck limits, subscriptions, and peer counts.

## Publication

1. Verify [tag protection](https://github.com/SaiDotFun/nibiru/issues/3262)
   and identify the reviewed commit on main. Run the CosmoGuard workflow
   manually there and check both long storage jobs.
2. Inspect the GHCR index for the main build's `sha-<first seven commit characters>`
   tag. Match both Linux architectures and the build commit. Pin the index
   digest on testnet and record the rollout and rollback evidence.
3. After approval, tag that same commit `lib/cosmoguard/v6.2.0`. The workflow
   builds by digest and publishes `ghcr.io/saidotfun/cosmoguard:6.2.0` and
   `:latest` after both storage jobs pass. Check both architectures again.
   The stable build embeds a different version, so verify its own digest.
