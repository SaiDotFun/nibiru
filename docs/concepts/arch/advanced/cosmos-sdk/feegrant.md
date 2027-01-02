---
sidebar_position: 1
---

# Fee Sponsorship After Retirement

A fee grant allowed another account to pay transaction fees from a sponsor's
balance. The grant recorded permission. The coins stayed in the sponsor's
account, so removing an unused allowance requires no refund.

After the retirement upgrade, omit `--fee-granter` from CLI commands and leave
`AuthInfo.fee.granter` empty in signed transactions. A transaction that names
a granter fails even when that account is also the payer. Rebuild and sign
any pending sponsored transaction with the intended payer.

Historical transactions still decode. Grant creation, revocation and allowance
queries are unavailable on upgraded nodes.
