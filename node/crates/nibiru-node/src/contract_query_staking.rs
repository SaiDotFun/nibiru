//! What contracts may ask about staking and its rewards, as `StakingQuerier`
//! and `DistributionQuerier` of x/wasm/keeper/query_plugins.go answer it. The
//! records are in the contracts x-staking and x-distribution.

use nibiru_node_types::KvRead;
use nibiru_node_wasm_host::{self as wasm, encode_address, keys, sdk};
use nibiru_std::cw::{DistributionQuery, StakingQuery, Uint512};
use nibiru_std::proto::cosmos::staking::v1beta1::{
    BondStatus, Delegation, Validator,
};
use serde::{Deserialize, Serialize};
use serde_json::json;

use crate::block::STAKING;
use crate::contract_query_modules::{parse, plain, Query};
use crate::messages::{
    distribution_error, DISTRIBUTION, NO_DELEGATION, NO_VALIDATOR,
};
use crate::queries::{from_json, from_proto, proto_decimal};
use crate::queries_staking::{stored_validator, tokens, Staking, DELEGATION};
use crate::tx::go_json;

/// The validators by power, and the redelegations by where they go.
const BY_POWER: u8 = 0x23;
const REDELEGATION_BY_DESTINATION: u8 = 0x36;

const ACCOUNT: &str = "nibi";
const OPERATOR: &str = "nibivaloper";

#[derive(Serialize)]
struct ValidatorJson {
    address: String,
    commission: String,
    max_commission: String,
    max_change_rate: String,
}

#[derive(Clone, Serialize)]
struct CoinJson {
    denom: String,
    amount: String,
}

#[derive(Serialize)]
struct DelegationJson {
    delegator: String,
    validator: String,
    amount: CoinJson,
}

#[derive(Serialize)]
struct FullDelegation {
    #[serde(flatten)]
    delegation: DelegationJson,
    accumulated_rewards: Vec<CoinJson>,
    can_redelegate: CoinJson,
}

/// A coin with 18 decimals.
#[derive(Clone, Deserialize, Serialize)]
struct DecCoin {
    amount: String,
    denom: String,
}

#[derive(Serialize)]
struct ValidatorRewards {
    reward: Vec<DecCoin>,
    validator_address: String,
}

/// `{"name": value}` in Go's JSON.
fn object(name: &str, value: impl Serialize) -> Vec<u8> {
    format!("{{\"{name}\":{}}}", go_json(&value)).into_bytes()
}

/// Go's text of a decimal that protobuf holds as an integer.
fn decimal(units: &str) -> String {
    let digits = format!("{:0>19}", units.trim_start_matches('-'));
    let (whole, fraction) = digits.split_at(digits.len() - 18);
    let sign = if units.starts_with('-') { "-" } else { "" };
    format!("{sign}{whole}.{fraction}")
}

fn validator_json(v: Validator) -> ValidatorJson {
    let commission = v.commission.unwrap_or_default();
    let rates = commission.commission_rates.unwrap_or_default();
    ValidatorJson {
        address: v.operator_address,
        commission: decimal(&rates.rate),
        max_commission: decimal(&rates.max_rate),
        max_change_rate: decimal(&rates.max_change_rate),
    }
}

pub(crate) fn staking(
    q: &mut Query,
    query: &StakingQuery,
) -> wasm::Result<Vec<u8>> {
    let invalid = |text: &str, prefix| {
        parse(text, prefix)
            .map_err(|_| sdk::INVALID_ADDRESS.wrap(text.to_string()))
    };
    let prefix = q.records(STAKING)?;
    let kv = q.kv();
    let staking = Staking { view: &kv, prefix };
    match query {
        StakingQuery::BondedDenom {} => {
            let params = staking.params().map_err(plain)?;
            Ok(object("denom", params.bond_denom))
        }
        StakingQuery::AllValidators {} => {
            let params = staking.params().map_err(plain)?;
            let start = staking.key(BY_POWER, &[]);
            let end = keys::prefix_end(&start);
            let mut validators = vec![];
            for row in kv.range(Some(&start), Some(&end), true)? {
                if validators.len() == params.max_validators as usize {
                    break;
                }
                let v = staking.validator(&row?.1).map_err(plain)?;
                if v.status == BondStatus::Bonded as i32 {
                    validators.push(validator_json(v));
                }
            }
            Ok(object("validators", validators))
        }
        StakingQuery::Validator { address } => {
            let address = parse(address, OPERATOR)?;
            let found = staking.find_validator(&address).map_err(plain)?;
            Ok(object("validator", found.map(validator_json)))
        }
        StakingQuery::AllDelegations { delegator } => {
            let start =
                staking.key(DELEGATION, &[&invalid(delegator, ACCOUNT)?]);
            let end = keys::prefix_end(&start);
            // Go reads all of these before it looks up the first validator.
            let mut found = vec![];
            for row in kv.range(Some(&start), Some(&end), false)? {
                found.push(from_proto(&row?.1).map_err(plain)?);
            }
            let denom = staking.params().map_err(plain)?.bond_denom;
            let delegations = found
                .into_iter()
                .map(|d: Delegation| {
                    let of = stored_validator(&d.validator_address);
                    let v = of.and_then(|of| staking.validator(&of));
                    delegation_json(d, &v.map_err(plain)?, &denom)
                })
                .collect::<wasm::Result<Vec<_>>>()?;
            Ok(object("delegations", delegations))
        }
        StakingQuery::Delegation {
            delegator,
            validator,
        } => {
            let from = invalid(delegator, ACCOUNT)?;
            let to = invalid(validator, OPERATOR)?;
            let key = staking.key(DELEGATION, &[&from, &to]);
            let Some(record) = kv.get(&key)? else {
                // Go leaves an empty delegation out.
                return Ok(b"{}".into());
            };
            let found: Delegation = from_proto(&record).map_err(plain)?;
            let of = staking.validator(&to).map_err(plain)?;
            let denom = staking.params().map_err(plain)?.bond_denom;
            let delegation = delegation_json(found, &of, &denom)?;
            let start = staking.key(REDELEGATION_BY_DESTINATION, &[&to, &from]);
            let end = keys::prefix_end(&start);
            let mut arriving = kv.range(Some(&start), Some(&end), false)?;
            // Go refuses to move on what is still arriving.
            let can_redelegate = match arriving.next().transpose()? {
                None => delegation.amount.clone(),
                Some(_) => CoinJson {
                    denom,
                    amount: "0".into(),
                },
            };
            drop(arriving);
            let whole = |coin: DecCoin| CoinJson {
                denom: coin.denom,
                amount: coin.amount.split('.').next().unwrap_or("0").into(),
            };
            let rewards = delegation_rewards(q, delegator, validator)?;
            let full = FullDelegation {
                delegation,
                accumulated_rewards: rewards.into_iter().map(whole).collect(),
                can_redelegate,
            };
            Ok(object("delegation", full))
        }
        other => Err(crate::modules::unsupported(format!("{other:?}"))),
    }
}

fn delegation_json(
    delegation: Delegation,
    of: &Validator,
    denom: &str,
) -> wasm::Result<DelegationJson> {
    let amount = CoinJson {
        denom: denom.into(),
        amount: tokens(of, &delegation.shares).map_err(plain)?,
    };
    Ok(DelegationJson {
        delegator: delegation.delegator_address,
        validator: delegation.validator_address,
        amount,
    })
}

pub(crate) fn distribution(
    q: &mut Query,
    query: &DistributionQuery,
) -> wasm::Result<Vec<u8>> {
    match query {
        DistributionQuery::DelegatorWithdrawAddress { delegator_address } => {
            let delegator = parse(delegator_address, ACCOUNT)?;
            let records = q.records(DISTRIBUTION)?;
            let key = [&records[..], b"\0\x01w", &delegator].concat();
            let address = match q.kv().get(&key)? {
                Some(record) => from_json(&record).map_err(plain)?,
                None => encode_address(&delegator),
            };
            Ok(object("withdraw_address", address))
        }
        DistributionQuery::DelegationRewards {
            delegator_address,
            validator_address,
        } => {
            let rewards =
                delegation_rewards(q, delegator_address, validator_address)?;
            Ok(object("rewards", rewards))
        }
        DistributionQuery::DelegationTotalRewards { delegator_address } => {
            total_rewards(q, delegator_address)
        }
        DistributionQuery::DelegatorValidators { delegator_address } => {
            let delegator = parse(delegator_address, ACCOUNT)?;
            let mut validators = vec![];
            let (start, end) = delegations(q, &delegator)?;
            for row in q.kv().range(Some(&start), Some(&end), false)? {
                let d: Delegation = from_proto(&row?.1).map_err(plain)?;
                validators.push(d.validator_address);
            }
            // Go has no list at all if there is nothing in it.
            let found = (!validators.is_empty()).then_some(validators);
            Ok(object("validators", found))
        }
        other => Err(crate::modules::unsupported(format!("{other:?}"))),
    }
}

/// The range of the delegations of an account.
fn delegations(q: &Query, delegator: &[u8]) -> wasm::Result<(Vec<u8>, Vec<u8>)> {
    let prefix = q.records(STAKING)?;
    let view: &dyn KvRead = &*q.store;
    let start = Staking { view, prefix }.key(DELEGATION, &[delegator]);
    let end = keys::prefix_end(&start);
    Ok((start, end))
}

/// `Querier.DelegationRewards`.
fn delegation_rewards(
    q: &mut Query,
    delegator: &str,
    validator: &str,
) -> wasm::Result<Vec<DecCoin>> {
    if delegator.is_empty() {
        return Err(wasm::Error::undefined("empty delegator address"));
    }
    let to = parse(validator, OPERATOR)?;
    let prefix = q.records(STAKING)?;
    let kv = q.kv();
    let staking = Staking { view: &kv, prefix };
    if staking.find_validator(&to).map_err(plain)?.is_none() {
        return Err(NO_VALIDATOR.wrap(validator.to_string()));
    }
    let from = parse(delegator, ACCOUNT)?;
    if kv.get(&staking.key(DELEGATION, &[&from, &to]))?.is_none() {
        return Err(NO_DELEGATION.error());
    }
    pending_rewards(q, delegator, validator)
}

/// What x-distribution would pay now.
fn pending_rewards(
    q: &mut Query,
    delegator: &str,
    validator: &str,
) -> wasm::Result<Vec<DecCoin>> {
    let contract = q.contract(DISTRIBUTION)?;
    // Go writes the addresses again, in lower case.
    let msg = json!({ "delegation_rewards": {
        "delegator": delegator.to_lowercase(),
        "validator": validator.to_lowercase(),
    }})
    .to_string();
    let answer = q
        .run(|host, ctx, state| {
            host.query_smart(ctx, state, &contract, msg.as_bytes())
        })
        .map_err(|error| distribution_error(error, false))?;
    let coins: Vec<DecCoin> = serde_json::from_slice(&answer)
        .map_err(|e| wasm::Error::undefined(e.to_string()))?;
    coins
        .into_iter()
        .map(|coin| {
            let amount = proto_decimal(&coin.amount).map_err(plain)?;
            let amount = decimal(&amount);
            Ok(DecCoin { amount, ..coin })
        })
        .collect()
}

/// Go asks the contract for each delegation while its iterator is open.
fn total_rewards(q: &mut Query, delegator: &str) -> wasm::Result<Vec<u8>> {
    #[derive(Serialize)]
    struct Response {
        rewards: Vec<ValidatorRewards>,
        total: Vec<DecCoin>,
    }
    let from = parse(delegator, ACCOUNT)?;
    let (start, end) = delegations(q, &from)?;
    let prefix = q.records(STAKING)?;
    let mut rewards = vec![];
    let mut total: Vec<DecCoin> = vec![];
    // The contract needs the store that an open iterator would hold. An iterator
    // costs the same to open at a record as to move on from it, so this opens
    // one again for each move.
    let mut row = first(&q.kv(), &start, &end)?;
    while let Some((key, value)) = row {
        let d: Delegation = from_proto(&value).map_err(plain)?;
        let to = stored_validator(&d.validator_address).map_err(plain)?;
        let kv = q.kv();
        let staking = Staking {
            view: &kv,
            prefix: prefix.clone(),
        };
        staking.validator(&to).map_err(plain)?;
        let reward = pending_rewards(q, delegator, &d.validator_address)?;
        add(&mut total, &reward)?;
        rewards.push(ValidatorRewards {
            reward,
            validator_address: d.validator_address,
        });
        first(&q.kv(), &key, &end)?;
        row = first(&*q.store, &[&key[..], &[0]].concat(), &end)?;
    }
    Ok(go_json(&Response { rewards, total }).into_bytes())
}

fn first(
    store: &dyn KvRead,
    start: &[u8],
    end: &[u8],
) -> wasm::Result<Option<(Vec<u8>, Vec<u8>)>> {
    let mut rows = store.range(Some(start), Some(end), false)?;
    Ok(rows.next().transpose()?)
}

/// `DecCoins.Add`: one coin for each denom, in their order.
fn add(total: &mut Vec<DecCoin>, more: &[DecCoin]) -> wasm::Result<()> {
    let units = |coin: &DecCoin| {
        let units = proto_decimal(&coin.amount).map_err(plain)?;
        Uint512::try_from(units.as_str())
            .map_err(|e| wasm::Error::undefined(e.to_string()))
    };
    for coin in more {
        match total.binary_search_by(|c| c.denom.cmp(&coin.denom)) {
            Err(at) => total.insert(at, coin.clone()),
            Ok(at) => {
                let sum = units(&total[at])?
                    .checked_add(units(coin)?)
                    .map_err(|e| wasm::Error::Panic(e.to_string()))?;
                total[at].amount = decimal(&sum.to_string());
            }
        }
    }
    Ok(())
}
