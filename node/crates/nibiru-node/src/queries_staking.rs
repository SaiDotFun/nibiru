//! Staking queries, as in x/staking/keeper/grpc_query.go. The x-staking contract
//! keeps the keys and values of the Go module, so this reads both.

use std::fmt::Display;

use nibiru_node_fees::{module_address, sdk, Bank, NativeBank};
use nibiru_node_store::store_key;
use nibiru_node_types::KvRead;
use nibiru_std::cw::Uint512;
use nibiru_std::proto::cosmos::base::v1beta1::Coin;
use nibiru_std::proto::cosmos::staking::v1beta1::*;
use prost::Message;

use crate::queries::{
    address, contract_store, from_proto, paginate, request, status, PageRequest,
};
use crate::{Error, Result};

const VALIDATOR: u8 = 0x21;
pub(crate) const DELEGATION: u8 = 0x31;
const UNBONDING: u8 = 0x32;
const UNBONDING_BY_VALIDATOR: u8 = 0x33;
const REDELEGATION: u8 = 0x34;
const REDELEGATION_BY_SOURCE: u8 = 0x35;
const PARAMS: u8 = 0x51;

/// 10^18, the unit of Go's decimals.
const ONE: u64 = 1_000_000_000_000_000_000;

/// Every request with one text and a page: a status or an address.
#[derive(Clone, PartialEq, prost::Message)]
struct ListRequest {
    #[prost(string, tag = "1")]
    text: String,
    #[prost(message, optional, tag = "2")]
    pagination: Option<PageRequest>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct RedelegationsRequest {
    #[prost(string, tag = "1")]
    delegator: String,
    #[prost(string, tag = "2")]
    source: String,
    #[prost(string, tag = "3")]
    destination: String,
    #[prost(message, optional, tag = "4")]
    pagination: Option<PageRequest>,
}

pub(crate) fn answer(
    view: &dyn KvRead,
    method: &str,
    data: &[u8],
) -> Result<Option<Vec<u8>>> {
    let prefix = contract_store(view, "x/staking")?
        .unwrap_or_else(|| store_key("staking", b""));
    let staking = Staking { view, prefix };
    Ok(Some(match method {
        "Validators" => staking.validators(request(data)?)?,
        "ValidatorDelegations" => {
            staking.validator_delegations(request(data)?)?
        }
        "DelegatorDelegations" => {
            staking.delegator_delegations(request(data)?)?
        }
        "ValidatorUnbondingDelegations" => {
            staking.validator_unbonding(request(data)?)?
        }
        "DelegatorUnbondingDelegations" => {
            staking.delegator_unbonding(request(data)?)?
        }
        "Redelegations" => staking.redelegations(request(data)?)?,
        "Pool" => staking.pool()?,
        _ => return Ok(None),
    }))
}

/// The records of the module, in its contract or in its own store.
pub(crate) struct Staking<'a> {
    pub view: &'a dyn KvRead,
    pub prefix: Vec<u8>,
}

impl Staking<'_> {
    /// A key: its kind, then each address after its length.
    pub fn key(&self, kind: u8, addresses: &[&[u8]]) -> Vec<u8> {
        let mut key = [&self.prefix[..], &[kind]].concat();
        for address in addresses {
            // Addresses have at most 255 bytes.
            key.push(address.len() as u8);
            key.extend_from_slice(address);
        }
        key
    }

    pub fn params(&self) -> Result<Params> {
        let record = self.view.get(&self.key(PARAMS, &[]))?;
        from_proto(&record.unwrap_or_default())
    }

    pub fn find_validator(&self, address: &[u8]) -> Result<Option<Validator>> {
        let record = self.view.get(&self.key(VALIDATOR, &[address]))?;
        record.map(|record| from_proto(&record)).transpose()
    }

    pub fn validator(&self, address: &[u8]) -> Result<Validator> {
        self.find_validator(address)?
            .ok_or_else(|| status("Internal", "validator does not exist"))
    }

    fn validators(&self, request: ListRequest) -> Result<Vec<u8>> {
        let wanted = BondStatus::from_str_name(&request.text)
            .filter(|s| *s != BondStatus::Unspecified);
        if wanted.is_none() && !request.text.is_empty() {
            return Err(status(
                "InvalidArgument",
                format!("invalid validator status {}", request.text),
            ));
        }
        let (validators, pagination) = paginate(
            self.view,
            &self.key(VALIDATOR, &[]),
            request.pagination,
            |_, value| {
                let validator: Validator = from_proto(value)?;
                let hit = wanted.is_none_or(|s| s as i32 == validator.status);
                Ok(hit.then_some(validator))
            },
        )?;
        Ok(QueryValidatorsResponse {
            validators,
            pagination,
        }
        .encode_to_vec())
    }

    /// Go has no index for this and reads every delegation.
    fn validator_delegations(&self, request: ListRequest) -> Result<Vec<u8>> {
        not_empty("validator", &request.text)?;
        // Go parses the address once per record, so an error is `Internal`,
        // and a chain without delegations has none.
        let address = validator_address(&request.text);
        let (delegations, pagination) = paginate(
            self.view,
            &self.key(DELEGATION, &[]),
            request.pagination,
            |_, value| {
                let wanted =
                    address.as_ref().map_err(|e| status("Internal", e))?;
                let delegation: Delegation = from_proto(value)?;
                let of = stored_validator(&delegation.validator_address)?;
                Ok((of == *wanted).then_some(delegation))
            },
        )?;
        Ok(QueryValidatorDelegationsResponse {
            delegation_responses: self.with_balances(delegations)?,
            pagination,
        }
        .encode_to_vec())
    }

    fn delegator_delegations(&self, request: ListRequest) -> Result<Vec<u8>> {
        not_empty("delegator", &request.text)?;
        let delegator = account(&request.text).map_err(sdk::invalid_request)?;
        let (delegations, pagination) = paginate(
            self.view,
            &self.key(DELEGATION, &[&delegator]),
            request.pagination,
            |_, value| from_proto(value).map(Some),
        )?;
        Ok(QueryDelegatorDelegationsResponse {
            delegation_responses: self.with_balances(delegations)?,
            pagination,
        }
        .encode_to_vec())
    }

    fn with_balances(
        &self,
        delegations: Vec<Delegation>,
    ) -> Result<Vec<DelegationResponse>> {
        let denom = self.params()?.bond_denom;
        let with_balance = |delegation: Delegation| {
            let address = stored_validator(&delegation.validator_address)?;
            let validator = self.validator(&address)?;
            let balance = Coin {
                denom: denom.clone(),
                amount: tokens(&validator, &delegation.shares)?,
            };
            Ok(DelegationResponse {
                delegation: Some(delegation),
                balance: Some(balance),
            })
        };
        delegations.into_iter().map(with_balance).collect()
    }

    fn validator_unbonding(&self, request: ListRequest) -> Result<Vec<u8>> {
        not_empty("validator", &request.text)?;
        let validator =
            validator_address(&request.text).map_err(sdk::invalid_request)?;
        let (unbonding_responses, pagination) = paginate(
            self.view,
            &self.key(UNBONDING_BY_VALIDATOR, &[&validator]),
            request.pagination,
            |index, _| {
                // The rest of an index key is the delegator with its length.
                let delegator = index.get(1..).unwrap_or_default();
                self.indexed(self.key(UNBONDING, &[delegator, &validator]))
            },
        )?;
        Ok(QueryValidatorUnbondingDelegationsResponse {
            unbonding_responses,
            pagination,
        }
        .encode_to_vec())
    }

    /// The record that an index entry points to.
    fn indexed<T: Message + Default>(&self, key: Vec<u8>) -> Result<Option<T>> {
        let record = self.view.get(&key)?.ok_or_else(|| {
            Error::Node("staking index without its record".into())
        })?;
        from_proto(&record).map(Some)
    }

    fn delegator_unbonding(&self, request: ListRequest) -> Result<Vec<u8>> {
        not_empty("delegator", &request.text)?;
        let delegator = account(&request.text).map_err(sdk::invalid_request)?;
        let (unbonding_responses, pagination) = paginate(
            self.view,
            &self.key(UNBONDING, &[&delegator]),
            request.pagination,
            |_, value| from_proto(value).map(Some),
        )?;
        Ok(QueryDelegatorUnbondingDelegationsResponse {
            unbonding_responses,
            pagination,
        }
        .encode_to_vec())
    }

    fn redelegations(&self, request: RedelegationsRequest) -> Result<Vec<u8>> {
        let RedelegationsRequest {
            delegator,
            source,
            destination,
            pagination: page,
        } = request;
        // Go reports every error of these lookups as `Internal`.
        let internal = |e: String| status("Internal", e);
        let given = [&delegator, &source, &destination].map(|s| !s.is_empty());
        let (found, pagination) = match given {
            [true, true, true] => {
                let from = account(&delegator).map_err(internal)?;
                let (source_address, to) = (
                    validator_address(&source).map_err(internal)?,
                    validator_address(&destination).map_err(internal)?,
                );
                let key = self.key(REDELEGATION, &[&from, &source_address, &to]);
                let Some(record) = self.view.get(&key)? else {
                    return Err(status("Internal", format!(
                        "rpc error: code = NotFound desc = redelegation not found for delegator address {delegator} from validator address {source}"
                    )));
                };
                (vec![from_proto(&record)?], None)
            }
            [false, true, false] => {
                let source = validator_address(&source).map_err(internal)?;
                paginate(
                    self.view,
                    &self.key(REDELEGATION_BY_SOURCE, &[&source]),
                    page,
                    |index, _| {
                        let corrupt =
                            || Error::Node("corrupt redelegation index".into());
                        let (&length, rest) =
                            index.split_first().ok_or_else(corrupt)?;
                        let (from, to) = rest
                            .split_at_checked(length.into())
                            .ok_or_else(corrupt)?;
                        let to = to.get(1..).ok_or_else(corrupt)?;
                        self.indexed(
                            self.key(REDELEGATION, &[from, &source, to]),
                        )
                    },
                )?
            }
            _ => paginate(
                self.view,
                &self.key(
                    REDELEGATION,
                    &[&account(&delegator).map_err(internal)?],
                ),
                page,
                |_, value| from_proto(value).map(Some),
            )?,
        };
        Ok(QueryRedelegationsResponse {
            redelegation_responses: found
                .into_iter()
                .map(|r| self.redelegation(r))
                .collect::<Result<_>>()?,
            pagination,
        }
        .encode_to_vec())
    }

    fn redelegation(
        &self,
        mut found: Redelegation,
    ) -> Result<RedelegationResponse> {
        let address = stored_validator(&found.validator_dst_address)?;
        let validator = self.validator(&address)?;
        let entries = std::mem::take(&mut found.entries)
            .into_iter()
            .map(|mut entry| {
                // Go's response leaves this count out.
                entry.unbonding_on_hold_ref_count = 0;
                Ok(RedelegationEntryResponse {
                    balance: tokens(&validator, &entry.shares_dst)?,
                    redelegation_entry: Some(entry),
                })
            })
            .collect::<Result<_>>()?;
        Ok(RedelegationResponse {
            redelegation: Some(found),
            entries,
        })
    }

    fn pool(&self) -> Result<Vec<u8>> {
        let denom = self.params()?.bond_denom;
        let balance = |pool: &str| -> Result<String> {
            let address = module_address(pool);
            Ok(NativeBank.balance(self.view, &address, &denom)?.to_string())
        };
        let pool = Some(Pool {
            not_bonded_tokens: balance("not_bonded_tokens_pool")?,
            bonded_tokens: balance("bonded_tokens_pool")?,
        });
        Ok(QueryPoolResponse { pool }.encode_to_vec())
    }
}

fn not_empty(role: &str, address: &str) -> Result<()> {
    if address.is_empty() {
        return Err(status(
            "InvalidArgument",
            format!("{role} address cannot be empty"),
        ));
    }
    Ok(())
}

type Address = std::result::Result<Vec<u8>, String>;

fn validator_address(text: &str) -> Address {
    address(text, "nibivaloper")
}

fn account(text: &str) -> Address {
    address(text, "nibi")
}

pub(crate) fn stored_validator(text: &str) -> Result<Vec<u8>> {
    validator_address(text).map_err(corrupt)
}

fn corrupt(what: impl Display) -> Error {
    Error::Node(format!("corrupt staking record: {what}"))
}

/// `TokensFromShares(shares).TruncateInt()`. Go rounds the quotient to 18
/// decimals, half to even, before it cuts them off.
pub(crate) fn tokens(validator: &Validator, shares: &str) -> Result<String> {
    let number = |text: &str| Uint512::try_from(text).map_err(corrupt);
    let one = Uint512::from(ONE);
    let quotient = number(shares)?
        .checked_mul(number(&validator.tokens)?)
        .and_then(|n| n.checked_mul(one))
        .and_then(|n| n.checked_mul(one))
        .map_err(corrupt)?
        .checked_div(number(&validator.delegator_shares)?)
        .map_err(corrupt)?;
    let (whole, rest) = (quotient / one, quotient % one);
    let half = Uint512::from(ONE / 2);
    let odd = whole % Uint512::from(2u8) == Uint512::one();
    let up = rest > half || (rest == half && odd);
    let rounded = if up { whole + Uint512::one() } else { whole };
    Ok((rounded / one).to_string())
}
