//! A contract's response: its events, sub-messages and replies.

use std::collections::BTreeMap;

use nibiru_node_fees::{validate_denom, Coin, TxGas, U256};
use nibiru_node_types::{AnyMsg, Event, GasMeter};
use nibiru_std::cw::Binary;
use nibiru_std::proto::cosmos::{
    bank::v1beta1::MsgSend,
    base::v1beta1::Coin as ProtoCoin,
    gov::v1::{MsgVote, MsgVoteWeighted, WeightedVoteOption},
    staking::v1beta1::{MsgBeginRedelegate, MsgDelegate, MsgUndelegate},
};
use prost::Message;
use ruint::aliases::U512;
use serde_json::value::RawValue;

use crate::error::{sdk, wasm, Error, Result};
use crate::gas;
use crate::gojson::Fresh;
use crate::host::{Ctx, State, WasmHost};
use crate::proto::{
    self, MsgClearAdmin, MsgExecuteContract, MsgFundCommunityPool,
    MsgInstantiateContract, MsgInstantiateContract2, MsgMigrateContract,
    MsgSetWithdrawAddress, MsgUpdateAdmin, MsgWithdrawDelegatorReward,
};
use crate::wire::{
    self, Attribute, CosmosMsg, Reply, ReplyOk, ReplyOn, ReplyResult, Response,
    Vote, WasmMsg,
};
use crate::{address, keys, msg};

/// Native stack to have before a call, and how much to add when there is less.
const STACK_RESERVE: usize = 1 << 20;
const STACK_SEGMENT: usize = 8 << 20;

impl WasmHost {
    /// Records a response's events and runs its messages. Returns the data of
    /// the call, which the last reply with data replaces.
    pub(crate) fn handle_response(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        response: Option<Response>,
    ) -> Result<Option<Vec<u8>>> {
        let response = response.ok_or_else(|| {
            Error::Panic("contract returned no response".into())
        })?;
        state
            .gas
            .consume(gas::events(&response.attributes, &response.events))?;
        let dispatch = |e: Error| e.wrap("dispatch");
        if !response.attributes.is_empty() {
            let event =
                contract_event("wasm".into(), &response.attributes, contract);
            state.events.push(event.map_err(dispatch)?);
        }
        let mut custom = vec![];
        for event in &response.events {
            let kind = event.kind.trim();
            if kind.len() <= 2 {
                let message = format!("Event type too short: '{kind}'");
                return Err(dispatch(wasm::INVALID_EVENT.wrap(message)));
            }
            let kind = format!("wasm-{kind}");
            custom.push(
                contract_event(kind, &event.attributes, contract)
                    .map_err(dispatch)?,
            );
        }
        state.events.extend(custom);
        let replied = self
            .run_messages(ctx, state, contract, response.messages)
            .map_err(|e| dispatch(e.wrap("submessages")))?;
        Ok(replied.or(response.data.map(|data| data.0)))
    }

    fn run_messages(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        messages: Vec<wire::SubMsg>,
    ) -> Result<Option<Vec<u8>>> {
        let mut data = None;
        for sub in messages {
            if sub.reply_on == ReplyOn::Unset {
                return Err(wasm::INVALID.wrap("replyOn value"));
            }
            let is_wasm = sub.msg.wasm.is_some();
            let result =
                self.run_message(ctx, state, contract, sub.msg, sub.gas_limit);
            let result = match (result, sub.reply_on) {
                (Ok(_), ReplyOn::Never | ReplyOn::Error) => continue,
                (Ok((events, data)), _) => ReplyResult {
                    ok: Some(ReplyOk {
                        events: if is_wasm {
                            reply_events(events)
                        } else {
                            vec![]
                        },
                        data: Binary(data),
                    }),
                    error: None,
                },
                (Err(error), ReplyOn::Never | ReplyOn::Success) => {
                    return Err(error)
                }
                (Err(error), _) => match error.redacted() {
                    Some(text) => ReplyResult {
                        ok: None,
                        error: Some(text),
                    },
                    None => return Err(error),
                },
            };
            let reply = Reply { id: sub.id, result };
            let replied = self
                .reply(ctx, state, contract, &reply)
                .map_err(|e| e.wrap("reply"))?;
            data = replied.or(data);
        }
        Ok(data)
    }

    /// Runs one sub-message under a checkpoint. On success its writes and
    /// events reach the caller. The gas always does.
    fn run_message(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        msg: CosmosMsg,
        gas_limit: Option<u64>,
    ) -> Result<(Vec<Event>, Vec<u8>)> {
        let is_wasm = msg.wasm.is_some();
        let remaining = state.gas.limit().wrapping_sub(state.gas.used());
        let mut events = vec![];
        let branch = state.store.checkpoint();
        let store = &mut *state.store;
        let call = |gas: &mut dyn GasMeter| {
            let state = &mut State {
                store,
                gas,
                events: &mut events,
            };
            // Makes sure there is enough native stack for the next call.
            stacker::maybe_grow(STACK_RESERVE, STACK_SEGMENT, || {
                self.dispatch(ctx, state, contract, msg)
            })
        };
        let result = match gas_limit.filter(|limit| *limit < remaining) {
            None => call(state.gas),
            Some(limit) => {
                let mut limited = TxGas::finite(limit);
                match call(&mut limited) {
                    Err(Error::OutOfGas) => {
                        state.gas.consume(limit)?;
                        Err(sdk::OUT_OF_GAS.wrap("SubMsg hit gas limit"))
                    }
                    // Go adds the gas after the call, which a panic skips.
                    Err(error @ Error::Panic(_)) => Err(error),
                    result => {
                        state.gas.consume(limited.used())?;
                        result
                    }
                }
            }
        };
        let data = match result {
            Ok(data) => data,
            Err(error) => {
                state.store.revert(branch);
                return Err(error);
            }
        };
        state.store.commit(branch);

        events.retain(|event| event.kind != "message");
        if is_wasm {
            // Go sorts the copy for the reply, which shares memory with the
            // recorded events, so both end up sorted.
            for event in &mut events {
                event.attributes.sort_by(|a, b| a.0.cmp(&b.0));
            }
        }
        state.events.extend_from_slice(&events);
        Ok((events, data))
    }

    /// Runs one message. The result of a custom part is final. Any other
    /// message that is unknown leaves its burn, if it has one.
    pub(crate) fn dispatch(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        mut msg: CosmosMsg,
    ) -> Result<Vec<u8>> {
        if let Some(custom) = msg.custom.0.take() {
            self.role_message(ctx, state, contract, custom)?;
            return Ok(vec![]);
        }
        let burn = msg.bank.as_mut().and_then(|bank| bank.burn.take());
        let result = match encode(contract, msg) {
            Ok(None) => Ok(vec![]),
            Ok(Some(msg)) => self.run_any(ctx, state, contract, &msg),
            Err(error) => Err(error),
        };
        match (result, burn) {
            (Err(error), Some(burn)) if error.is(&wasm::UNKNOWN_MSG) => {
                let coins = coins(&burn.amount)?;
                if coins.is_empty() {
                    return Err(wasm::EMPTY.wrap("amount"));
                }
                self.burn(state, contract, &coins)?;
                Ok(vec![])
            }
            (Err(error), None) if error.is(&wasm::UNKNOWN_MSG) => {
                Err(unknown_message())
            }
            (result, _) => result,
        }
    }

    fn role_message(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        msg: String,
    ) -> Result<()> {
        let msg = RawValue::from_string(msg)
            .map_err(|e| Error::undefined(e.to_string()))?;
        let mut events = vec![];
        if let Some(callback) =
            ctx.callback.filter(|call| call.contract == contract)
        {
            let result = self.chain.role_message(
                ctx,
                state.store,
                state.gas,
                &mut events,
                callback.role,
                &msg,
            );
            callback.events.borrow_mut().extend(events);
            return result;
        }
        // Go looks the role up without gas.
        let role = state.store.get(&keys::x_role(contract))?;
        let role = String::from_utf8(role.unwrap_or_default())
            .map_err(|e| Error::Store(format!("corrupt role: {e}")))?;
        if role.is_empty() {
            return Err(match ctx.callback {
                Some(_) => Error::undefined("unauthorized X contract operation"),
                None => unknown_message(),
            });
        }
        let result = self.chain.role_effect(
            ctx,
            state.store,
            state.gas,
            &mut events,
            &role,
            &msg,
        );
        // A failed message leaves no events in the block, but Go's staking
        // module keeps those of its own call.
        match ctx.role_call.filter(|call| call.contract == contract) {
            Some(call) => call.events.borrow_mut().extend(events),
            None => state.events.extend(events),
        }
        result
    }

    /// Runs an encoded message signed by `sender`.
    pub(crate) fn run_any(
        &self,
        ctx: &Ctx,
        state: &mut State,
        sender: &[u8],
        msg: &AnyMsg,
    ) -> Result<Vec<u8>> {
        if let Some(name) = msg.type_url.strip_prefix(msg::TYPE_PREFIX) {
            return self.run_wasm_msg(ctx, state, sender, name, &msg.value);
        }
        let result =
            self.chain
                .execute(ctx, state.store, state.gas, sender, msg)?;
        state.events.extend(result.events);
        Ok(result.data)
    }
}

fn unknown_message() -> Error {
    wasm::UNKNOWN_MSG.wrap("no handler found")
}

fn unknown_variant(kind: &str) -> Error {
    wasm::UNKNOWN_MSG.wrap(format!("unknown variant of {kind}"))
}

fn contract_event(
    kind: String,
    attributes: &[Attribute],
    contract: &[u8],
) -> Result<Event> {
    let mut out = Ordered::default();
    out.set("_contract_address", &address::encode(contract));
    for Attribute { key, value } in attributes {
        let invalid = |message| Err(wasm::INVALID_EVENT.wrap(message));
        let (name, text) = (key.trim(), value.trim());
        if name.is_empty() {
            return invalid(format!("Empty attribute key. Value: {value}"));
        }
        if text.is_empty() {
            return invalid(format!("Empty attribute value. Key: {name}"));
        }
        if name.starts_with('_') {
            return invalid(format!(
                "Attribute key starts with reserved prefix _: '{name}'"
            ));
        }
        out.set(name, text);
    }
    Ok(Event {
        kind,
        attributes: out.attributes,
    })
}

/// Attributes with unique keys. The first use of a key fixes its position and
/// the last one its value.
#[derive(Default)]
struct Ordered {
    attributes: Vec<(String, String)>,
    positions: BTreeMap<String, usize>,
}

impl Ordered {
    fn set(&mut self, key: &str, value: &str) {
        match self.positions.get(key) {
            Some(i) => self.attributes[*i].1 = value.into(),
            None => {
                self.positions.insert(key.into(), self.attributes.len());
                self.attributes.push((key.into(), value.into()));
            }
        }
    }
}

fn reply_events(events: Vec<Event>) -> Vec<wire::Event> {
    let attributes = |event: &Event| {
        let mut unique = Ordered::default();
        event
            .attributes
            .iter()
            .for_each(|(key, value)| unique.set(key, value));
        unique
            .attributes
            .into_iter()
            .map(|(key, value)| Attribute { key, value })
            .collect()
    };
    events
        .into_iter()
        .map(|event| wire::Event {
            attributes: Fresh(attributes(&event)),
            kind: event.kind,
        })
        .collect()
}

fn coin(coin: &wire::Coin) -> Result<Coin> {
    let wire::Coin { denom, amount } = coin;
    let invalid = || sdk::INVALID_COINS.wrap(format!("{amount}{denom}"));
    let (negative, digits) = match amount.as_bytes().first() {
        Some(b'-') => (true, &amount[1..]),
        Some(b'+') => (false, &amount[1..]),
        _ => (false, amount.as_str()),
    };
    if digits.is_empty() || !digits.bytes().all(|b| b.is_ascii_digit()) {
        return Err(invalid());
    }
    let value = U256::from_str_radix(digits, 10).map_err(|_| invalid())?;
    validate_denom(denom).map_err(Error::undefined)?;
    if negative && !value.is_zero() {
        return Err(Error::undefined(format!("negative coin amount: -{value}")));
    }
    Ok(Coin {
        denom: denom.clone(),
        amount: value,
    })
}

/// Sums coins by denom, in denom order, without zeros.
fn coins(list: &[wire::Coin]) -> Result<Vec<Coin>> {
    let mut sums = BTreeMap::<String, U256>::new();
    for item in list {
        let Coin { denom, amount } = coin(item)?;
        let sum = sums.entry(denom).or_default();
        *sum = sum
            .checked_add(amount)
            .ok_or_else(|| Error::Panic("integer overflow".into()))?;
    }
    sums.retain(|_, amount| !amount.is_zero());
    Ok(sums
        .into_iter()
        .map(|(denom, amount)| Coin { denom, amount })
        .collect())
}

fn proto_coin(coin: Coin) -> ProtoCoin {
    ProtoCoin {
        denom: coin.denom,
        amount: coin.amount.to_string(),
    }
}

/// Coins for the messages that this crate reads itself.
fn proto_coins(list: &[wire::Coin]) -> Result<Vec<proto::Coin>> {
    let coin = |coin: Coin| proto::Coin {
        denom: coin.denom.into(),
        amount: coin.amount.to_string(),
    };
    Ok(coins(list)?.into_iter().map(coin).collect())
}

fn any(type_url: &str, msg: impl Message) -> AnyMsg {
    AnyMsg {
        type_url: type_url.into(),
        value: msg.encode_to_vec(),
    }
}

/// Encodes a contract's message with the contract as its signer. A burn has no
/// encoding. The first set
/// field wins, in the Go node's order. `None` means there is nothing to do.
pub(crate) fn encode(contract: &[u8], msg: CosmosMsg) -> Result<Option<AnyMsg>> {
    let sender = address::encode(contract);
    let any = if let Some(bank) = msg.bank {
        let send = bank.send.ok_or_else(|| unknown_variant("Bank"))?;
        if send.amount.is_empty() {
            return Ok(None);
        }
        any(
            "/cosmos.bank.v1beta1.MsgSend",
            MsgSend {
                from_address: sender,
                to_address: send.to_address,
                amount: coins(&send.amount)?
                    .into_iter()
                    .map(proto_coin)
                    .collect(),
            },
        )
    } else if let Some(msg) = msg.distribution {
        if let Some(set) = msg.set_withdraw_address {
            any(
                "/cosmos.distribution.v1beta1.MsgSetWithdrawAddress",
                MsgSetWithdrawAddress {
                    delegator_address: sender,
                    withdraw_address: set.address,
                },
            )
        } else if let Some(withdraw) = msg.withdraw_delegator_reward {
            any(
                "/cosmos.distribution.v1beta1.MsgWithdrawDelegatorReward",
                MsgWithdrawDelegatorReward {
                    delegator_address: sender,
                    validator_address: withdraw.validator,
                },
            )
        } else {
            let fund = msg
                .fund_community_pool
                .ok_or_else(|| unknown_variant("Distribution"))?;
            any(
                "/cosmos.distribution.v1beta1.MsgFundCommunityPool",
                MsgFundCommunityPool {
                    amount: proto_coins(&fund.amount)?,
                    depositor: sender,
                },
            )
        }
    } else if let Some(msg) = msg.staking {
        if let Some(delegate) = msg.delegate {
            any(
                "/cosmos.staking.v1beta1.MsgDelegate",
                MsgDelegate {
                    delegator_address: sender,
                    validator_address: delegate.validator,
                    amount: Some(proto_coin(coin(&delegate.amount)?)),
                },
            )
        } else if let Some(redelegate) = msg.redelegate {
            any(
                "/cosmos.staking.v1beta1.MsgBeginRedelegate",
                MsgBeginRedelegate {
                    delegator_address: sender,
                    validator_src_address: redelegate.src_validator,
                    validator_dst_address: redelegate.dst_validator,
                    amount: Some(proto_coin(coin(&redelegate.amount)?)),
                },
            )
        } else {
            let undelegate =
                msg.undelegate.ok_or_else(|| unknown_variant("Staking"))?;
            any(
                "/cosmos.staking.v1beta1.MsgUndelegate",
                MsgUndelegate {
                    delegator_address: sender,
                    validator_address: undelegate.validator,
                    amount: Some(proto_coin(coin(&undelegate.amount)?)),
                },
            )
        }
    } else if let Some(msg) = msg.stargate {
        AnyMsg {
            type_url: msg.type_url,
            value: msg.value.0,
        }
    } else if let Some(msg) = msg.wasm {
        encode_wasm(sender, msg)?
    } else if let Some(msg) = msg.gov {
        let option = |vote: Vote| match vote {
            Vote::Unset => Err(wasm::INVALID.wrap("vote option")),
            vote => Ok(vote as i32),
        };
        if let Some(vote) = msg.vote {
            any(
                "/cosmos.gov.v1.MsgVote",
                MsgVote {
                    proposal_id: vote.proposal_id,
                    voter: sender,
                    option: option(vote.vote)?,
                    metadata: String::new(),
                },
            )
        } else {
            let vote =
                msg.vote_weighted.ok_or_else(|| unknown_variant("gov"))?;
            let mut options = vec![];
            for (i, weighted) in vote.options.iter().enumerate() {
                options.push(WeightedVoteOption {
                    weight: decimal(&weighted.weight).map_err(|e| {
                        Error::undefined(e)
                            .wrap(format!("weight for vote {}", i + 1))
                    })?,
                    option: option(weighted.option)?,
                });
            }
            any(
                "/cosmos.gov.v1.MsgVoteWeighted",
                MsgVoteWeighted {
                    proposal_id: vote.proposal_id,
                    voter: sender,
                    options,
                    metadata: String::new(),
                },
            )
        }
    } else {
        return Err(unknown_variant("Wasm"));
    };
    Ok(Some(any))
}

fn encode_wasm(sender: String, msg: WasmMsg) -> Result<AnyMsg> {
    let sender = sender.into_bytes();
    Ok(if let Some(msg) = msg.execute {
        any(
            "/cosmwasm.wasm.v1.MsgExecuteContract",
            MsgExecuteContract {
                sender,
                contract: msg.contract_addr.into(),
                msg: msg.msg.0,
                funds: proto_coins(&msg.funds)?,
            },
        )
    } else if let Some(msg) = msg.instantiate {
        any(
            "/cosmwasm.wasm.v1.MsgInstantiateContract",
            MsgInstantiateContract {
                sender,
                admin: msg.admin.into(),
                code_id: msg.code_id,
                label: msg.label.into(),
                msg: msg.msg.0,
                funds: proto_coins(&msg.funds)?,
            },
        )
    } else if let Some(msg) = msg.instantiate2 {
        any(
            "/cosmwasm.wasm.v1.MsgInstantiateContract2",
            MsgInstantiateContract2 {
                sender,
                admin: msg.admin.into(),
                code_id: msg.code_id,
                label: msg.label.into(),
                msg: msg.msg.0,
                funds: proto_coins(&msg.funds)?,
                salt: msg.salt.0,
                fix_msg: false,
            },
        )
    } else if let Some(msg) = msg.migrate {
        any(
            "/cosmwasm.wasm.v1.MsgMigrateContract",
            MsgMigrateContract {
                sender,
                contract: msg.contract_addr.into(),
                code_id: msg.new_code_id,
                msg: msg.msg.0,
            },
        )
    } else if let Some(msg) = msg.clear_admin {
        any(
            "/cosmwasm.wasm.v1.MsgClearAdmin",
            MsgClearAdmin {
                sender,
                contract: msg.contract_addr.into(),
            },
        )
    } else {
        let msg = msg.update_admin.ok_or_else(|| unknown_variant("Wasm"))?;
        any(
            "/cosmwasm.wasm.v1.MsgUpdateAdmin",
            MsgUpdateAdmin {
                sender,
                new_admin: msg.admin.into(),
                contract: msg.contract_addr.into(),
            },
        )
    })
}

/// Go's `LegacyNewDecFromStr`, written out with all 18 decimals.
fn decimal(text: &str) -> Result<String, String> {
    const PRECISION: usize = 18;
    let (negative, text) = match text.strip_prefix('-') {
        Some(rest) => (true, rest),
        None => (false, text),
    };
    if text.is_empty() {
        return Err("decimal string cannot be empty".into());
    }
    let parts: Vec<&str> = text.split('.').collect();
    let (whole, fraction) = match parts[..] {
        [whole] => (whole, ""),
        [whole, fraction] if whole.is_empty() || fraction.is_empty() => {
            return Err("invalid decimal length".into())
        }
        [whole, fraction] => (whole, fraction),
        _ => return Err("invalid decimal string".into()),
    };
    if fraction.len() > PRECISION {
        let over = PRECISION as i64 - fraction.len() as i64;
        return Err(format!(
            "value '{text}' exceeds max precision by {over} decimal places: \
             max precision {PRECISION}"
        ));
    }
    // Go joins the parts and parses an integer, which may have its own sign.
    let zeros = "0".repeat(PRECISION - fraction.len());
    let joined = [whole, fraction, &zeros].concat();
    let (inner_negative, digits) = match joined.as_bytes()[0] {
        b'-' => (true, &joined[1..]),
        b'+' => (false, &joined[1..]),
        _ => (false, joined.as_str()),
    };
    if digits.is_empty() || !digits.bytes().all(|b| b.is_ascii_digit()) {
        return Err(format!(
            "failed to set decimal string with base 10: {joined}"
        ));
    }
    let one = U512::from(10u64.pow(PRECISION as u32));
    let value = U512::from_str_radix(digits, 10)
        .ok()
        .filter(|value| *value < one << 256)
        .ok_or("out of range: invalid decimal string")?;
    let sign = if negative != inner_negative && !value.is_zero() {
        "-"
    } else {
        ""
    };
    let (whole, fraction) = value.div_rem(one);
    Ok(format!("{sign}{whole}.{fraction:0>PRECISION$}"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn coins_are_summed_sorted_and_checked() {
        let list = |items: &[(&str, &str)]| {
            let list: Vec<_> = items
                .iter()
                .map(|(amount, denom)| wire::Coin {
                    denom: denom.to_string(),
                    amount: amount.to_string(),
                })
                .collect();
            coins(&list).map(|c| nibiru_node_fees::coins_to_string(&c))
        };
        let ok = [("2", "unibi"), ("1", "abc"), ("+3", "unibi"), ("-0", "zzz")];
        assert_eq!(list(&ok).unwrap(), "1abc,5unibi");
        let code = |items| list(items).unwrap_err().redacted().unwrap();
        assert_eq!(code(&[("1.5", "unibi")]), "codespace: sdk, code: 10");
        assert_eq!(code(&[("-1", "unibi")]), "codespace: undefined, code: 1");
        assert_eq!(code(&[("1", "u")]), "codespace: undefined, code: 1");
    }

    #[test]
    fn repeated_attribute_keys_keep_position_and_take_the_last_value() {
        let attribute = |key: &str, value: &str| Attribute {
            key: key.into(),
            value: value.into(),
        };
        let list = [
            attribute(" b ", "1"),
            attribute("a", "2"),
            attribute("b", "3 "),
        ];
        let event = contract_event("wasm".into(), &list, &[1; 32]).unwrap();
        let pairs: Vec<_> = event.attributes[1..]
            .iter()
            .map(|(k, v)| (k.as_str(), v.as_str()))
            .collect();
        assert_eq!(pairs, [("b", "3"), ("a", "2")]);
        for bad in [("", "v"), ("k", " "), ("_k", "v")] {
            let bad = [attribute(bad.0, bad.1)];
            assert!(contract_event("wasm".into(), &bad, &[1; 32]).is_err());
        }
    }

    #[test]
    fn decimals_match_legacy_dec_text() {
        assert_eq!(decimal("0.25").unwrap(), "0.250000000000000000");
        assert_eq!(decimal("01").unwrap(), "1.000000000000000000");
        for (text, want) in
            [("+1", "1."), ("--1", "1."), ("-+2.5", "-2.5"), ("+", "0.")]
        {
            assert_eq!(
                decimal(text).unwrap(),
                format!("{want:0<width$}", width = want.find('.').unwrap() + 19)
            );
        }
        for bad in [
            "",
            "-",
            "1.",
            ".5",
            "-.5",
            "a",
            "0.1234567890123456789",
            "1.2.3",
            "1.-2",
            "---1",
        ] {
            assert!(decimal(bad).is_err(), "{bad}");
        }
    }
}
