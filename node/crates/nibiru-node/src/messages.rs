//! The transaction messages of staking, slashing, distribution and gov, which
//! the contracts registered for these roles execute. Each message becomes the
//! contract call that the Go node's adapter makes, with the same JSON text,
//! because the contract pays gas for its length.

use base64::{engine::general_purpose::STANDARD, Engine};
use bech32::{primitives::decode::CheckedHrpstring, Bech32};
use nibiru_node_fees::{
    self as fees, bech32_address, module_address, validate_coins,
    validate_denom, Accounts, Bank, BankModule, Coin, GasKv, NativeBank,
    MSG_MULTI_SEND, MSG_SEND, U256,
};
use nibiru_node_store::{apply, Overlay};
use nibiru_node_tx::{parse_bech32, Int};
use nibiru_node_types::{AnyMsg, Event, ExecResult, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{
    self as wasm, encode_address, keys, sdk, wasm::EXECUTE_FAILED, Code, Ctx,
    State, WasmHost,
};
use nibiru_std::proto::cosmos::base::v1beta1::Coin as ProtoCoin;
use nibiru_std::proto::cosmos::{
    gov::v1 as gov, slashing::v1beta1 as slashing, staking::v1beta1 as staking,
};
use prost::Message;
use prost_types::Timestamp;
use serde::{Deserialize, Serialize};

use crate::block::STAKING;
use crate::gov::GOV;
use crate::messages_params::{proto_decimal, show, text_decimal, Decimal, ONE};
use crate::messages_upgrade::UPGRADE;
use crate::modules::upgrade_contract_key;
use crate::steps::{distribution_events, slashing_events};
use crate::tx::go_json;
use crate::{
    messages_native, messages_params, messages_sudo, messages_tokenfactory,
    messages_upgrade, messages_validator,
};

pub(crate) const DISTRIBUTION: &str = "x/distribution";
pub(crate) const SLASHING: &str = "x/slashing";

/// Go's `callGasCap`, for a message without a gas limit.
const GOV_CALL_GAS: u64 = 1_000_000_000;

macro_rules! errors {
    ($($name:ident = $space:literal $code:literal $text:literal;)*) => {$(
        pub(crate) const $name: Code =
            Code { codespace: $space, code: $code, text: $text };
    )*};
}

errors! {
    INVALID_VOTE = "gov" 7 "invalid vote option";
    INVALID_CONTENT = "gov" 5 "invalid proposal content";
    NO_PROPOSAL_MSGS = "gov" 11 "no messages proposed";
    INVALID_PROPOSAL_MSG = "gov" 12 "invalid proposal message";
    NO_DISTRIBUTION_INFO = "distribution" 5 "no delegation distribution info";
    NO_VALIDATOR_INFO = "distribution" 6 "no validator distribution info";
    NO_COMMISSION = "distribution" 7 "no validator commission to withdraw";
    SET_ADDRESS_DISABLED = "distribution" 8 "set withdraw address disabled";
    BAD_DISTRIBUTION = "distribution" 9
        "community pool does not have sufficient coins to distribute";
    NO_VALIDATOR = "distribution" 12 "validator does not exist";
    NO_DELEGATION = "distribution" 13 "delegation does not exist";
    UNKNOWN_VALIDATOR = "slashing" 2
        "address is not associated with any known validator";
    STILL_JAILED = "slashing" 4 "validator still jailed; cannot be unjailed";
    NOT_JAILED = "slashing" 5 "validator not jailed; cannot be unjailed";
    NO_SELF_DELEGATION = "slashing" 6
        "validator has no self-delegation; cannot be unjailed";
    LOW_SELF_DELEGATION = "slashing" 7
        "validator's self delegation less than minimum; cannot be unjailed";
}

/// The errors whose text x-distribution repeats, in Go's order.
const DISTRIBUTION_ERRORS: [Code; 7] = [
    NO_DISTRIBUTION_INFO,
    NO_VALIDATOR_INFO,
    NO_COMMISSION,
    SET_ADDRESS_DISABLED,
    BAD_DISTRIBUTION,
    NO_VALIDATOR,
    NO_DELEGATION,
];

/// The errors whose text x-slashing repeats, in Go's order.
const SLASHING_ERRORS: [Code; 5] = [
    UNKNOWN_VALIDATOR,
    STILL_JAILED,
    NOT_JAILED,
    NO_SELF_DELEGATION,
    LOW_SELF_DELEGATION,
];

/// Messages of `cosmos.distribution.v1beta1`, which nibiru-std does not export.
mod distribution {
    use super::ProtoCoin;
    pub use nibiru_node_wasm_host::proto::{
        MsgFundCommunityPool, MsgSetWithdrawAddress, MsgWithdrawDelegatorReward,
    };

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgWithdrawValidatorCommission {
        #[prost(string, tag = "1")]
        pub validator_address: String,
    }

    /// The response of both withdrawals.
    #[derive(Clone, PartialEq, prost::Message)]
    pub struct Withdrawn {
        #[prost(message, repeated, tag = "1")]
        pub amount: Vec<ProtoCoin>,
    }
}

/// A coin with Go's order of fields.
#[derive(Debug, Deserialize, PartialEq, Serialize)]
pub(crate) struct JsonCoin {
    denom: String,
    amount: String,
}

/// How the contract's answer becomes the response message.
#[derive(Clone, Copy, Debug, PartialEq)]
enum Answer {
    Empty,
    CompletionTime,
    Withdrawn,
    ProposalId,
}

/// A checked message as the call of a role's contract.
#[derive(Debug)]
pub(crate) struct Call {
    role: &'static str,
    signer: Vec<u8>,
    pub(crate) json: String,
    answer: Answer,
    /// Coins that go from the signer to the community pool. The contract then
    /// learns of them through `sudo`.
    funds: Option<Vec<Coin>>,
    /// The contract takes the call from the chain, not from the signer.
    sudo: bool,
    /// Why Go fails the message when it runs, after its fee.
    pub(crate) refusal: Option<wasm::Error>,
}

impl Call {
    pub(crate) fn new(
        role: &'static str,
        signer: Vec<u8>,
        json: String,
    ) -> Self {
        Self {
            role,
            signer,
            json,
            answer: Answer::Empty,
            funds: None,
            sudo: false,
            refusal: None,
        }
    }

    pub(crate) fn json(&self) -> &str {
        &self.json
    }

    pub(crate) fn signer(&self) -> &[u8] {
        &self.signer
    }

    pub(crate) fn by_sudo(self) -> Self {
        Self { sudo: true, ..self }
    }

    pub(crate) fn refused(self, refusal: wasm::Error) -> Self {
        Self {
            refusal: Some(refusal),
            ..self
        }
    }

    fn answers(self, answer: Answer) -> Self {
        Self { answer, ..self }
    }
}

/// JSON of an object. The caller lists the fields as Go writes them: sorted for
/// a map, in the order of declaration for a struct.
pub(crate) fn object(fields: &[(&str, String)]) -> String {
    let fields: Vec<_> = fields
        .iter()
        .map(|(name, json)| format!("\"{name}\":{json}"))
        .collect();
    format!("{{{}}}", fields.join(","))
}

pub(crate) fn action(name: &str, fields: &[(&str, String)]) -> String {
    object(&[(name, object(fields))])
}

pub(crate) fn decode<M: Message + Default>(msg: &AnyMsg) -> wasm::Result<M> {
    let name = msg.type_url.trim_start_matches('/');
    let value = nibiru_node_tx::canonical(name, &msg.value)
        .map_err(fees::Error::from)?;
    // This refuses text that is not UTF-8, as every transaction does from the
    // v3 height on.
    M::decode(&value[..])
        .map_err(|e| fees::sdk::tx_decode(e.to_string()).into())
}

/// An address with this prefix, or why Go refuses it.
pub(crate) fn parse_address(
    text: &str,
    prefix: &str,
) -> Result<Vec<u8>, String> {
    if text.trim().is_empty() {
        return Err("empty address string is not allowed".into());
    }
    // The decoder only says no. Go has a reason, and its own code for a length.
    parse_bech32(text, prefix).map_err(|_| {
        let checked = match CheckedHrpstring::new::<Bech32>(text) {
            Ok(checked) => checked,
            Err(e) => return format!("decoding bech32 failed: {e}"),
        };
        let found = checked.hrp().to_lowercase();
        let length = checked.byte_iter().count();
        if found != prefix {
            format!("invalid Bech32 prefix; expected {prefix}, got {found}")
        } else if length == 0 || length > 255 {
            format!("address length {length}")
        } else {
            "decoding bech32 failed: invalid incomplete group".into()
        }
    })
}

pub(crate) fn account(what: &str, text: &str) -> wasm::Result<Vec<u8>> {
    parse_address(text, "nibi")
        .map_err(|e| sdk::INVALID_ADDRESS.wrap(format!("{what}: {e}")))
}

/// The operator's account, which has the same bytes as the validator address.
pub(crate) fn operator(what: &str, text: &str) -> wasm::Result<Vec<u8>> {
    parse_address(text, "nibivaloper")
        .map_err(|e| sdk::INVALID_ADDRESS.wrap(format!("{what}: {e}")))
}

/// The error of Go's panic on a number whose field is empty.
pub(crate) fn nil_number() -> wasm::Error {
    fees::sdk::panicked("nil pointer dereference").into()
}

/// A protobuf `math.Int`. `None` is Go's nil: the text is empty.
pub(crate) fn proto_int(text: &str) -> wasm::Result<Option<Int>> {
    if text.is_empty() {
        return Ok(None);
    }
    Int::parse(text.as_bytes()).map(Some).ok_or_else(|| {
        fees::sdk::tx_decode(format!("invalid integer {text:?}")).into()
    })
}

/// The number if it is above zero.
pub(crate) fn positive(number: Option<Int>) -> wasm::Result<Option<U256>> {
    let Int { negative, abs } = number.ok_or_else(nil_number)?;
    Ok((!negative && !abs.is_zero()).then_some(abs))
}

pub(crate) fn json_coin(coin: &Coin) -> JsonCoin {
    JsonCoin {
        denom: coin.denom.clone(),
        amount: coin.amount.to_string(),
    }
}

/// One valid coin above zero, or `invalid request` with `text`.
pub(crate) fn positive_coin(
    coin: &Option<ProtoCoin>,
    text: &str,
) -> wasm::Result<Coin> {
    let coins = coin.as_ref().map(std::slice::from_ref).unwrap_or_default();
    valid_coins(coins)?
        .and_then(|mut coins| coins.pop())
        .ok_or_else(|| sdk::INVALID_REQUEST.wrap(text))
}

/// Go's `Coins.Validate`, where `None` is its error. An empty amount panics,
/// but only if no check before it fails.
pub(crate) fn valid_coins(
    coins: &[ProtoCoin],
) -> wasm::Result<Option<Vec<Coin>>> {
    let amounts = coins.iter().map(|coin| proto_int(&coin.amount));
    let amounts = amounts.collect::<wasm::Result<Vec<_>>>()?;
    let mut valid: Vec<Coin> = vec![];
    for (coin, amount) in coins.iter().zip(amounts) {
        let sorted = valid.last().is_none_or(|last| last.denom < coin.denom);
        if validate_denom(&coin.denom).is_err() || !sorted {
            return Ok(None);
        }
        let Some(amount) = positive(amount)? else {
            return Ok(None);
        };
        valid.push(Coin::new(coin.denom.clone(), amount));
    }
    Ok(Some(valid))
}

/// The JSON of a deposit. Go panics on coins that do not form a valid set, but
/// lets the contract see zero amounts and the order of the message.
fn deposit_coins(coins: &[ProtoCoin]) -> wasm::Result<String> {
    let invalid = |e: String| wasm::Error::from(fees::sdk::panicked(e));
    let all = coins
        .iter()
        .map(|coin| match proto_int(&coin.amount)? {
            None => Err(nil_number()),
            Some(amount) if amount.negative => {
                Err(invalid("negative deposit amount".into()))
            }
            Some(amount) => Ok(Coin::new(coin.denom.clone(), amount.abs)),
        })
        .collect::<wasm::Result<Vec<_>>>()?;
    let mut set = all.clone();
    set.retain(|coin| !coin.amount.is_zero());
    set.sort_by(|a, b| a.denom.cmp(&b.denom));
    validate_coins(&set).map_err(invalid)?;
    Ok(go_json(&all.iter().map(json_coin).collect::<Vec<_>>()))
}

fn vote_option(option: i32) -> wasm::Result<&'static str> {
    use gov::VoteOption::*;
    let known = gov::VoteOption::try_from(option);
    Ok(match known {
        Ok(Yes) => "yes",
        Ok(Abstain) => "abstain",
        Ok(No) => "no",
        Ok(NoWithVeto) => "no_with_veto",
        Ok(Unspecified) => {
            return Err(INVALID_VOTE.wrap("VOTE_OPTION_UNSPECIFIED"))
        }
        Err(_) => return Err(INVALID_VOTE.wrap(option)),
    })
}

/// The names and weights of a split vote. An old message has each weight as an
/// integer, which Go prints as a decimal.
fn weighted_options(
    options: &[gov::WeightedVoteOption],
    old: bool,
) -> wasm::Result<Vec<(&'static str, String)>> {
    if options.is_empty() {
        return Err(sdk::INVALID_REQUEST.wrap("[]"));
    }
    let mut total: Decimal = 0;
    let mut named: Vec<(&str, String)> = vec![];
    for option in options {
        let weight = if old {
            Some(proto_decimal(&option.weight)?.ok_or_else(nil_number)?)
        } else {
            text_decimal(&option.weight)
        };
        let name = vote_option(option.option)?;
        let weight = weight
            .filter(|weight| (1..=ONE).contains(weight))
            .ok_or_else(|| INVALID_VOTE.wrap(name))?;
        if named.iter().any(|(used, _)| *used == name) {
            return Err(INVALID_VOTE.wrap("Duplicated vote option"));
        }
        total += weight;
        let text = if old {
            show(weight)
        } else {
            option.weight.clone()
        };
        named.push((name, text));
    }
    match total {
        ONE => Ok(named),
        _ if total > ONE => Err(INVALID_VOTE.wrap("Total weight overflow 1.00")),
        _ => Err(INVALID_VOTE.wrap("Total weight lower than 1.00")),
    }
}

fn vote_call(
    voter: Vec<u8>,
    proposal_id: u64,
    options: &[(&str, &str)],
    metadata: &str,
) -> Call {
    let options: Vec<_> = options
        .iter()
        .map(|(option, weight)| {
            object(&[("option", go_json(option)), ("weight", go_json(weight))])
        })
        .collect();
    let fields = [
        ("metadata", go_json(&metadata)),
        ("options", format!("[{}]", options.join(","))),
        ("proposal_id", proposal_id.to_string()),
    ];
    Call::new(GOV, voter, action("vote", &fields))
}

/// `ValidateBasic` of any message that a proposal can hold.
pub(crate) fn validate_proposed(msg: &AnyMsg) -> wasm::Result<()> {
    match msg.type_url.as_str() {
        MSG_SEND | MSG_MULTI_SEND => Ok(BankModule::validate(msg)?),
        // shortcut: the messages of other modules pass unchecked, where Go
        // checks them too. Add each one when this node can run it.
        _ if !validate(msg)? => crate::evm_messages::validate(msg).map(drop),
        _ => Ok(()),
    }
}

/// Refuses what Go's `ValidateBasic` refuses, and returns whether this node has
/// the message.
pub(crate) fn validate(msg: &AnyMsg) -> wasm::Result<bool> {
    Ok(parse(msg)?.is_some()
        || messages_sudo::validate(msg)?
        || messages_tokenfactory::validate(msg)?
        || messages_native::validate(msg)?)
}

/// Checks a message in Go's order and writes its contract call. `None` is a
/// message of another module.
fn parse(msg: &AnyMsg) -> wasm::Result<Option<Call>> {
    const DELEGATOR: &str = "invalid delegator address";
    const VALIDATOR: &str = "invalid validator address";
    let old = msg.type_url.starts_with("/cosmos.gov.v1beta1.");
    Ok(Some(match msg.type_url.as_str() {
        "/cosmos.staking.v1beta1.MsgDelegate" => {
            let m: staking::MsgDelegate = decode(msg)?;
            let signer = account(DELEGATOR, &m.delegator_address)?;
            operator(VALIDATOR, &m.validator_address)?;
            let amount = positive_coin(&m.amount, "invalid delegation amount")?;
            let fields = [
                ("amount", go_json(&json_coin(&amount))),
                ("validator", go_json(&m.validator_address)),
            ];
            Call::new(STAKING, signer, action("delegate", &fields))
        }
        "/cosmos.staking.v1beta1.MsgUndelegate" => {
            let m: staking::MsgUndelegate = decode(msg)?;
            let signer = account(DELEGATOR, &m.delegator_address)?;
            operator(VALIDATOR, &m.validator_address)?;
            let amount = positive_coin(&m.amount, "invalid shares amount")?;
            let fields = [
                ("amount", go_json(&json_coin(&amount))),
                ("validator", go_json(&m.validator_address)),
            ];
            Call::new(STAKING, signer, action("undelegate", &fields))
                .answers(Answer::CompletionTime)
        }
        "/cosmos.staking.v1beta1.MsgBeginRedelegate" => {
            let m: staking::MsgBeginRedelegate = decode(msg)?;
            let signer = account(DELEGATOR, &m.delegator_address)?;
            let source = "invalid source validator address";
            operator(source, &m.validator_src_address)?;
            let destination = "invalid destination validator address";
            operator(destination, &m.validator_dst_address)?;
            let amount = positive_coin(&m.amount, "invalid shares amount")?;
            let fields = [
                ("amount", go_json(&json_coin(&amount))),
                ("validator_dst", go_json(&m.validator_dst_address)),
                ("validator_src", go_json(&m.validator_src_address)),
            ];
            Call::new(STAKING, signer, action("begin_redelegate", &fields))
                .answers(Answer::CompletionTime)
        }
        "/cosmos.staking.v1beta1.MsgCancelUnbondingDelegation" => {
            let m: staking::MsgCancelUnbondingDelegation = decode(msg)?;
            let signer = account(DELEGATOR, &m.delegator_address)?;
            operator(VALIDATOR, &m.validator_address)?;
            let amount = positive_coin(&m.amount, "invalid amount")?;
            if m.creation_height <= 0 {
                return Err(sdk::INVALID_REQUEST.wrap("invalid height"));
            }
            let fields = [
                ("amount", go_json(&json_coin(&amount))),
                ("creation_height", m.creation_height.to_string()),
                ("validator", go_json(&m.validator_address)),
            ];
            let json = action("cancel_unbonding_delegation", &fields);
            Call::new(STAKING, signer, json)
        }
        "/cosmos.distribution.v1beta1.MsgSetWithdrawAddress" => {
            let m: distribution::MsgSetWithdrawAddress = decode(msg)?;
            let signer = account(DELEGATOR, &m.delegator_address)?;
            let to = account("invalid withdraw address", &m.withdraw_address)?;
            let fields = [("withdraw_address", go_json(&bech32_address(&to)))];
            let json = action("set_withdraw_address", &fields);
            Call::new(DISTRIBUTION, signer, json)
        }
        "/cosmos.distribution.v1beta1.MsgWithdrawDelegatorReward" => {
            let m: distribution::MsgWithdrawDelegatorReward = decode(msg)?;
            let signer = account(DELEGATOR, &m.delegator_address)?;
            operator(VALIDATOR, &m.validator_address)?;
            // Go writes the address again, which gives lower case.
            let validator = m.validator_address.to_ascii_lowercase();
            let fields = [("validator", go_json(&validator))];
            let json = action("withdraw_delegator_reward", &fields);
            Call::new(DISTRIBUTION, signer, json).answers(Answer::Withdrawn)
        }
        "/cosmos.distribution.v1beta1.MsgWithdrawValidatorCommission" => {
            let m: distribution::MsgWithdrawValidatorCommission = decode(msg)?;
            let signer = operator(VALIDATOR, &m.validator_address)?;
            let json = action("withdraw_validator_commission", &[]);
            Call::new(DISTRIBUTION, signer, json).answers(Answer::Withdrawn)
        }
        "/cosmos.distribution.v1beta1.MsgFundCommunityPool" => {
            let m: distribution::MsgFundCommunityPool = decode(msg)?;
            let funds = valid_coins(&m.amount)?
                .ok_or_else(|| sdk::INVALID_COINS.wrap("amount"))?;
            let signer = account("invalid depositor address", &m.depositor)?;
            let coins: Vec<_> = funds.iter().map(json_coin).collect();
            let fields = [("amount", go_json(&coins))];
            let json = action("community_pool_funded", &fields);
            Call {
                funds: Some(funds),
                ..Call::new(DISTRIBUTION, signer, json).by_sudo()
            }
        }
        "/cosmos.slashing.v1beta1.MsgUnjail" => {
            let m: slashing::MsgUnjail = decode(msg)?;
            let signer = operator("validator input address", &m.validator_addr)?;
            Call::new(SLASHING, signer, action("unjail", &[]))
        }
        "/cosmos.gov.v1.MsgSubmitProposal" => {
            let m: gov::MsgSubmitProposal = decode(msg)?;
            for (name, text) in [("title", &m.title), ("summary", &m.summary)] {
                if text.is_empty() {
                    let text = format!("proposal {name} cannot be empty");
                    return Err(sdk::INVALID_REQUEST.wrap(text));
                }
            }
            let signer = account("invalid proposer address", &m.proposer)?;
            let deposit = deposit_coins(&m.initial_deposit)?;
            if m.messages.is_empty() && m.metadata.is_empty() {
                let text = "either metadata or Msgs length must be non-nil";
                return Err(NO_PROPOSAL_MSGS.wrap(text));
            }
            let mut messages = vec![];
            for (i, m) in m.messages.iter().enumerate() {
                let msg = AnyMsg {
                    type_url: m.type_url.clone(),
                    value: m.value.to_vec(),
                };
                validate_proposed(&msg).map_err(|e| {
                    INVALID_PROPOSAL_MSG.wrap(format!("msg: {i}, err: {e}"))
                })?;
                messages.push(object(&[
                    ("type_url", go_json(&msg.type_url)),
                    ("value", go_json(&STANDARD.encode(&msg.value))),
                ]));
            }
            let fields = [
                ("initial_deposit", deposit),
                ("messages", format!("[{}]", messages.join(","))),
                ("metadata", go_json(&m.metadata)),
                ("summary", go_json(&m.summary)),
                ("title", go_json(&m.title)),
            ];
            Call::new(GOV, signer, action("submit_proposal", &fields))
                .answers(Answer::ProposalId)
        }
        // The old messages have the same fields, without the metadata.
        "/cosmos.gov.v1.MsgDeposit" | "/cosmos.gov.v1beta1.MsgDeposit" => {
            let m: gov::MsgDeposit = decode(msg)?;
            let signer = account("invalid depositor address", &m.depositor)?;
            if old {
                valid_coins(&m.amount)?
                    .ok_or_else(|| sdk::INVALID_COINS.wrap("amount"))?;
            }
            let fields = [
                ("amount", deposit_coins(&m.amount)?),
                ("proposal_id", m.proposal_id.to_string()),
            ];
            Call::new(GOV, signer, action("deposit", &fields))
        }
        "/cosmos.gov.v1.MsgVote" | "/cosmos.gov.v1beta1.MsgVote" => {
            let m: gov::MsgVote = decode(msg)?;
            let voter = account("invalid voter address", &m.voter)?;
            let option = [(vote_option(m.option)?, "1.000000000000000000")];
            vote_call(voter, m.proposal_id, &option, &m.metadata)
        }
        "/cosmos.gov.v1.MsgVoteWeighted"
        | "/cosmos.gov.v1beta1.MsgVoteWeighted" => {
            let m: gov::MsgVoteWeighted = decode(msg)?;
            let voter = account("invalid voter address", &m.voter)?;
            let options = weighted_options(&m.options, old)?;
            let options: Vec<_> =
                options.iter().map(|(o, w)| (*o, &w[..])).collect();
            vote_call(voter, m.proposal_id, &options, &m.metadata)
        }
        "/cosmos.gov.v1beta1.MsgSubmitProposal" => {
            // shortcut: old content is refused before the fee, see
            // `MsgExecLegacyContent`.
            let text = "this node has no handlers for legacy content";
            return Err(INVALID_CONTENT.wrap(text));
        }
        _ => {
            return Ok(match messages_params::parse(msg)? {
                Some(call) => Some(call),
                None => match messages_validator::parse(msg)? {
                    Some(call) => Some(call),
                    None => messages_upgrade::parse(msg)?,
                },
            })
        }
    }))
}

/// Runs a message whose signer was checked. `None` is a message of another
/// module. After an error nothing is written, and the gas is used.
pub(crate) fn run(
    host: &WasmHost,
    ctx: &Ctx,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    msg: &AnyMsg,
) -> wasm::Result<Option<ExecResult>> {
    let Some(call) = parse(msg)? else {
        if let Some(done) = messages_sudo::run(host, ctx, store, gas, msg)? {
            return Ok(Some(done));
        }
        if let Some(done) =
            messages_tokenfactory::run(host, ctx, store, gas, msg)?
        {
            return Ok(Some(done));
        }
        return messages_native::run(store, gas, msg);
    };
    // Go's adapters look here for the contract without gas.
    let key = match call.role {
        UPGRADE => upgrade_contract_key(),
        role => keys::x_contract(role),
    };
    let Some(contract) = store.get(&key)? else {
        return Ok(None);
    };
    if let Some(refusal) = call.refusal {
        return Err(refusal);
    }
    let before = gas.used();
    let mut branch = Overlay::new(&*store as &dyn KvRead);
    let (data, events) =
        run_call(host, ctx, &mut branch, gas, &contract, &call)?;
    let data = response(call.answer, &data)?;
    apply(branch.into_batch(), store)?;
    Ok(Some(ExecResult {
        data,
        events,
        gas_used: gas.used() - before,
    }))
}

fn run_call(
    host: &WasmHost,
    ctx: &Ctx,
    branch: &mut Overlay<&dyn KvRead>,
    gas: &mut dyn GasMeter,
    contract: &[u8],
    call: &Call,
) -> wasm::Result<(Vec<u8>, Vec<Event>)> {
    let json = call.json.as_bytes();
    if call.role == GOV {
        return run_gov(host, ctx, branch, gas, contract, call);
    }
    if call.role == UPGRADE {
        return messages_upgrade::run(host, ctx, branch, gas, contract, call);
    }
    if call.role == STAKING {
        if !call.sudo {
            // Go's Wasm keeper finds the contract again, for gas.
            GasKv::new(branch, gas).get(&keys::x_contract(STAKING))?;
        }
        let signer = (!call.sudo).then_some(&call.signer[..]);
        let mut wasm_events = vec![];
        let state = &mut State {
            store: branch,
            gas,
            events: &mut wasm_events,
        };
        let (data, events) = host
            .call_role(ctx, state, contract, signer, json)
            .map_err(staking_error)?;
        return Ok((data.unwrap_or_default(), events));
    }
    let mut paid = vec![];
    if let Some(funds) = &call.funds {
        let bank = &mut GasKv::new(branch, gas);
        let pool = read_module_account(bank, "distribution")?;
        paid = NativeBank.send(bank, &call.signer, &pool, funds)?;
    }
    let mut events = vec![];
    let state = &mut State {
        store: branch,
        gas,
        events: &mut events,
    };
    let result = if call.sudo {
        host.sudo(ctx, state, contract, json)
    } else {
        host.execute(ctx, state, contract, &call.signer, json, &[])
    };
    let (data, events) = if call.role == SLASHING {
        // Go restores the errors of this message only.
        let unjails = call.json == action("unjail", &[]);
        let data =
            result.map_err(|e| if unjails { slashing_error(e) } else { e })?;
        (data, slashing_events(&encode_address(contract), events))
    } else {
        let withdraws = call.answer == Answer::Withdrawn;
        let data = result.map_err(|e| distribution_error(e, withdraws))?;
        (data, distribution_events(events))
    };
    paid.extend(events);
    Ok((data.unwrap_or_default(), paid))
}

/// The address of a module account, after the read that Go pays for.
pub(crate) fn read_module_account(
    store: &dyn KvRead,
    name: &str,
) -> wasm::Result<[u8; 20]> {
    let address = module_address(name);
    match Accounts::get(store, &address)? {
        Some(_) => Ok(address),
        None => Err(wasm::Error::Store(format!("no module account {name}"))),
    }
}

/// Calls x-gov on a meter of its own and then charges the signer, as in Go.
fn run_gov(
    host: &WasmHost,
    ctx: &Ctx,
    branch: &mut Overlay<&dyn KvRead>,
    gas: &mut dyn GasMeter,
    contract: &[u8],
    call: &Call,
) -> wasm::Result<(Vec<u8>, Vec<Event>)> {
    let mut data = vec![];
    if call.answer == Answer::ProposalId {
        // The number that the new proposal gets.
        let key = [&keys::contract_store(contract)[..], b"next_proposal_id"];
        data = GasKv::new(branch, gas)
            .get(&key.concat())?
            .unwrap_or_default();
    }
    let limit = gas.limit().saturating_sub(gas.used()).min(GOV_CALL_GAS);
    let (used, result) = host.execute_callback(
        ctx,
        branch,
        GOV,
        &call.signer,
        call.json.as_bytes(),
        limit,
    );
    gas.consume(used)?;
    Ok((data, result?))
}

/// Encodes the response message of Go from the contract's answer.
fn response(answer: Answer, data: &[u8]) -> wasm::Result<Vec<u8>> {
    #[derive(Deserialize)]
    struct Completion {
        completion_time: Option<String>,
    }
    let invalid = |e: serde_json::Error| wasm::Error::undefined(e.to_string());
    Ok(match answer {
        Answer::Empty => vec![],
        Answer::CompletionTime => {
            let done: Completion =
                serde_json::from_slice(data).map_err(invalid)?;
            // Go's zero time, for a redelegation that is already complete.
            let mut time = Timestamp {
                seconds: -62_135_596_800,
                nanos: 0,
            };
            if let Some(nanos) = done.completion_time {
                let nanos: i64 = nanos
                    .parse()
                    .map_err(|e| wasm::Error::undefined(format!("{e}")))?;
                time.seconds = nanos.div_euclid(1_000_000_000);
                time.nanos = nanos.rem_euclid(1_000_000_000) as i32;
            }
            // A redelegation's response has the same field.
            staking::MsgUndelegateResponse {
                completion_time: Some(time),
            }
            .encode_to_vec()
        }
        Answer::Withdrawn => {
            let coins: Vec<JsonCoin> =
                serde_json::from_slice(data).map_err(invalid)?;
            let amount = coins
                .into_iter()
                .map(|JsonCoin { denom, amount }| ProtoCoin { denom, amount })
                .collect();
            distribution::Withdrawn { amount }.encode_to_vec()
        }
        Answer::ProposalId => {
            let proposal_id = match data {
                [] => 0,
                data => serde_json::from_slice(data).map_err(invalid)?,
            };
            gov::MsgSubmitProposalResponse { proposal_id }.encode_to_vec()
        }
    })
}

/// Restores the error that x-staking reports as `codespace/code: text`.
fn staking_error(error: wasm::Error) -> wasm::Error {
    let restored = || {
        let wasm::Error::Abci {
            codespace,
            code,
            message,
            ..
        } = &error
        else {
            return None;
        };
        if codespace != EXECUTE_FAILED.codespace || *code != EXECUTE_FAILED.code
        {
            return None;
        }
        let suffix = format!(": {}", EXECUTE_FAILED.text);
        let (id, text) = message.strip_suffix(&suffix)?.split_once(": ")?;
        let (space, code) = id.split_once('/')?;
        let digits = code.bytes().all(|c| c.is_ascii_digit());
        if !["staking", "sdk"].contains(&space) || !digits {
            return None;
        }
        // The contract's text ends with the text of the registered error.
        Some(wasm::Error::new(space, code.parse().ok()?, text))
    };
    restored().unwrap_or(error)
}

fn repeated<'a>(error: &wasm::Error, known: &'a [Code]) -> Option<&'a Code> {
    let wasm::Error::Abci { message, .. } = error else {
        return None;
    };
    known.iter().find(|code| message.contains(code.text))
}

fn distribution_error(error: wasm::Error, withdraws: bool) -> wasm::Error {
    let Some(known) = repeated(&error, &DISTRIBUTION_ERRORS) else {
        return error;
    };
    // A withdrawal has always reported these two under other codes.
    match known.code {
        12 if withdraws => NO_VALIDATOR_INFO.error(),
        13 if withdraws => NO_DISTRIBUTION_INFO.error(),
        _ => known.error(),
    }
}

fn slashing_error(error: wasm::Error) -> wasm::Error {
    repeated(&error, &SLASHING_ERRORS)
        .map_or(error, |code| code.wrap("x-slashing"))
}

#[cfg(test)]
mod tests {
    use super::*;
    use bech32::{ByteIterExt, Fe32, Fe32IterExt, Hrp};

    const ALICE: [u8; 20] = [1; 20];

    fn alice() -> String {
        encode_address(&ALICE)
    }

    fn validator() -> String {
        let hrp = Hrp::parse_unchecked("nibivaloper");
        bech32::encode::<Bech32>(hrp, &ALICE).unwrap()
    }

    fn coin(amount: &str) -> ProtoCoin {
        ProtoCoin {
            denom: "unibi".into(),
            amount: amount.into(),
        }
    }

    fn any(name: &str, msg: impl Message) -> AnyMsg {
        AnyMsg {
            type_url: format!("/cosmos.{name}"),
            value: msg.encode_to_vec(),
        }
    }

    fn call(name: &str, msg: impl Message) -> Call {
        parse(&any(name, msg)).unwrap().unwrap()
    }

    /// The codespace, code and text of the refusal.
    fn refusal(name: &str, msg: impl Message) -> (String, u32, String) {
        parts(parse(&any(name, msg)).unwrap_err())
    }

    fn parts(error: wasm::Error) -> (String, u32, String) {
        match error {
            wasm::Error::Abci {
                codespace,
                code,
                message,
                ..
            } => (codespace, code, message),
            other => panic!("{other}"),
        }
    }

    fn delegate(amount: &str) -> staking::MsgDelegate {
        staking::MsgDelegate {
            delegator_address: alice(),
            validator_address: validator(),
            amount: Some(coin(amount)),
        }
    }

    fn proposal(messages: Vec<AnyMsg>) -> gov::MsgSubmitProposal {
        let any = |m: AnyMsg| prost_types::Any {
            type_url: m.type_url,
            value: m.value,
        };
        gov::MsgSubmitProposal {
            messages: messages.into_iter().map(any).collect(),
            initial_deposit: vec![coin("5")],
            proposer: alice(),
            metadata: String::new(),
            title: "a <b>".into(),
            summary: "s".into(),
        }
    }

    #[test]
    fn a_message_becomes_the_call_that_go_makes() {
        let v = validator();
        let amount = r#"{"denom":"unibi","amount":"7"}"#;
        // Go writes a number again, so a leading zero is gone.
        let c = call("staking.v1beta1.MsgDelegate", delegate("007"));
        let json =
            format!(r#"{{"delegate":{{"amount":{amount},"validator":"{v}"}}}}"#);
        assert_eq!((c.role, c.json), (STAKING, json));
        assert_eq!((&c.signer[..], c.answer), (&ALICE[..], Answer::Empty));

        let msg = staking::MsgBeginRedelegate {
            delegator_address: alice(),
            validator_src_address: v.clone(),
            validator_dst_address: v.clone(),
            amount: Some(coin("7")),
        };
        let c = call("staking.v1beta1.MsgBeginRedelegate", msg);
        let json = format!(
            r#"{{"begin_redelegate":{{"amount":{amount},"validator_dst":"{v}","validator_src":"{v}"}}}}"#
        );
        assert_eq!((c.json, c.answer), (json, Answer::CompletionTime));

        let msg = slashing::MsgUnjail {
            validator_addr: v.clone(),
        };
        let c = call("slashing.v1beta1.MsgUnjail", msg);
        assert_eq!((c.role, &c.json[..]), (SLASHING, r#"{"unjail":{}}"#));
        assert_eq!(c.signer, ALICE);

        let msg = distribution::MsgWithdrawDelegatorReward {
            delegator_address: alice(),
            validator_address: v.clone(),
        };
        let c = call("distribution.v1beta1.MsgWithdrawDelegatorReward", msg);
        let json =
            format!(r#"{{"withdraw_delegator_reward":{{"validator":"{v}"}}}}"#);
        assert_eq!((c.json, c.answer), (json, Answer::Withdrawn));

        let msg = distribution::MsgFundCommunityPool {
            amount: vec![coin("7")],
            depositor: alice(),
        };
        let c = call("distribution.v1beta1.MsgFundCommunityPool", msg);
        let json =
            format!(r#"{{"community_pool_funded":{{"amount":[{amount}]}}}}"#);
        assert_eq!(c.json, json);
        assert_eq!(c.funds, Some(vec![Coin::new("unibi", U256::from(7))]));

        let msg = gov::MsgVote {
            proposal_id: 2,
            voter: alice(),
            option: 4,
            metadata: String::new(),
        };
        let json = r#"{"vote":{"metadata":"","options":[{"option":"no_with_veto","weight":"1.000000000000000000"}],"proposal_id":2}}"#;
        assert_eq!(call("gov.v1.MsgVote", msg).json, json);

        let inner = any("staking.v1beta1.MsgDelegate", delegate("7"));
        let value = STANDARD.encode(&inner.value);
        let c = call("gov.v1.MsgSubmitProposal", proposal(vec![inner]));
        let json = format!(
            r#"{{"submit_proposal":{{"initial_deposit":[{{"denom":"unibi","amount":"5"}}],"messages":[{{"type_url":"/cosmos.staking.v1beta1.MsgDelegate","value":"{value}"}}],"metadata":"","summary":"s","title":"a \u003cb\u003e"}}}}"#
        );
        assert_eq!((c.json, c.answer), (json, Answer::ProposalId));
    }

    #[test]
    fn an_amount_is_read_with_the_number_syntax_of_go() {
        for (text, want) in [("010", "8"), ("0x10", "16"), ("1_000", "1000")] {
            let json = call("staking.v1beta1.MsgDelegate", delegate(text)).json;
            let want = format!(r#""amount":"{want}""#);
            assert!(json.contains(&want), "{json}");
        }
    }

    #[test]
    fn an_address_has_no_leftover_bits() {
        let text = alice();
        let address = parse_address(&text, "nibi").unwrap();
        assert_eq!(address, ALICE);
        assert!(parse_address(&text.to_uppercase(), "nibi").is_ok());
        // 20 bytes fill 32 symbols. One more symbol has a valid checksum too.
        let hrp = Hrp::parse_unchecked("nibi");
        let symbols = address.iter().copied().bytes_to_fes().chain([Fe32::Q]);
        let long: String =
            symbols.with_checksum::<Bech32>(&hrp).chars().collect();
        assert!(parse_address(&long, "nibi").is_err());
        let error = parse_address(&text, "nibivaloper").unwrap_err();
        let want = "invalid Bech32 prefix; expected nibivaloper, got nibi";
        assert_eq!(error, want);
    }

    #[test]
    fn an_invalid_message_is_refused_with_the_code_of_go() {
        let name = "staking.v1beta1.MsgDelegate";
        for (amount, want) in [("", ("undefined", 111222)), ("x", ("sdk", 2))] {
            let (space, code, _) = refusal(name, delegate(amount));
            assert_eq!((&space[..], code), want, "{amount}");
        }
        for amount in ["0", "-1"] {
            let (space, code, text) = refusal(name, delegate(amount));
            assert_eq!((&space[..], code), ("sdk", 18), "{amount}");
            assert_eq!(text, "invalid delegation amount: invalid request");
        }
        let mut msg = delegate("1");
        msg.validator_address = alice();
        let (_, code, text) = refusal(name, msg);
        assert_eq!(code, 7);
        assert!(text.starts_with("invalid validator address: "), "{text}");

        let name = "gov.v1.MsgSubmitProposal";
        let (space, code, _) = refusal(name, proposal(vec![]));
        assert_eq!((&space[..], code), ("gov", 11));
        let bad = any("staking.v1beta1.MsgDelegate", delegate("0"));
        let (space, code, text) = refusal(name, proposal(vec![bad]));
        assert_eq!((&space[..], code), ("gov", 12));
        assert!(
            text.starts_with("msg: 0, err: invalid delegation"),
            "{text}"
        );
        let mut msg = proposal(vec![]);
        msg.initial_deposit = vec![coin("1"), coin("2")];
        let (space, code, _) = refusal(name, msg);
        assert_eq!((&space[..], code), ("undefined", 111222));

        for option in [0, 9] {
            let msg = gov::MsgVote {
                voter: alice(),
                option,
                ..Default::default()
            };
            let (space, code, _) = refusal("gov.v1.MsgVote", msg);
            assert_eq!((&space[..], code), ("gov", 7));
        }
        let split = |weights: &[(i32, &str)]| {
            let option = |&(option, weight): &(i32, &str)| {
                let weight = weight.into();
                gov::WeightedVoteOption { option, weight }
            };
            weighted_options(
                &weights.iter().map(option).collect::<Vec<_>>(),
                false,
            )
        };
        let named = split(&[(1, "0.70"), (3, "0.3")]).unwrap();
        assert_eq!(named, [("yes", "0.70".into()), ("no", "0.3".into())]);
        for bad in [
            &[][..],
            &[(1, "0.9")],
            &[(1, "1"), (3, "0.1")],
            &[(1, "0.5"), (1, "0.5")],
            &[(1, "1"), (3, "0")],
        ] {
            assert!(split(bad).is_err(), "{bad:?}");
        }
        let other = any("bank.v1beta1.MsgSend", gov::MsgVote::default());
        assert!(!validate(&other).unwrap());
    }

    #[test]
    fn a_contract_error_gets_the_code_of_the_module_back() {
        let failed = |text: &str| EXECUTE_FAILED.wrap(text);
        let text = "too low: not enough delegation shares";
        let error = staking_error(failed(&format!("staking/24: {text}")));
        assert_eq!(parts(error), ("staking".into(), 24, text.into()));
        for text in ["other/3: x", "staking/x: y", "no code"] {
            let (space, code, _) = parts(staking_error(failed(text)));
            assert_eq!((&space[..], code), ("wasm", 5), "{text}");
        }
        let error = || failed("validator does not exist");
        assert_eq!(parts(distribution_error(error(), false)).1, 12);
        let (_, code, text) = parts(distribution_error(error(), true));
        assert_eq!((code, &text[..]), (6, "no validator distribution info"));
        let error = slashing_error(failed(NOT_JAILED.text));
        let text = "x-slashing: validator not jailed; cannot be unjailed";
        assert_eq!(parts(error), ("slashing".into(), 5, text.into()));
        assert!(matches!(
            distribution_error(wasm::Error::OutOfGas, true),
            wasm::Error::OutOfGas
        ));
    }

    #[test]
    fn a_response_is_encoded_like_go() {
        let time = |json: &[u8]| {
            let bytes = response(Answer::CompletionTime, json).unwrap();
            let msg = staking::MsgUndelegateResponse::decode(&bytes[..]);
            let time = msg.unwrap().completion_time.unwrap();
            (time.seconds, time.nanos)
        };
        assert_eq!(time(br#"{"completion_time":"1000000005"}"#), (1, 5));
        let zero_time = (-62_135_596_800, 0);
        assert_eq!(time(br#"{"completion_time":null}"#), zero_time);

        let coins = br#"[{"denom":"unibi","amount":"190"}]"#;
        let bytes = response(Answer::Withdrawn, coins).unwrap();
        assert_eq!(hex::encode(bytes), "0a0c0a05756e6962691203313930");
        assert_eq!(response(Answer::Withdrawn, b"[]").unwrap(), b"");
        assert_eq!(response(Answer::ProposalId, b"2").unwrap(), [8, 2]);
    }
}
