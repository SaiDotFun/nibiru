---
sidebar_position: 1
---

# Account Authorizations After Retirement

The former `x/authz` module allowed one account to authorize another to
execute specific messages. Nibiru rejects grants, revocations and delegated
execution. The compatibility queries return empty grant lists.

The historical message types remain available to decode past transactions
and governance proposals. Contract administration and Wasm authorization
policies are independent of this module.
