//! The messages that only governance may send to staking, slashing,
//! distribution and gov, and the decimals of all their messages.

use nibiru_node_fees::{bech32_address, check_recipient, module_address};
use nibiru_node_fees::{validate_denom, Coin};
use nibiru_node_tx::Int;
use nibiru_node_types::AnyMsg;
use nibiru_node_wasm_host::{self as wasm, encode_address, sdk};
use nibiru_std::proto::cosmos::base::v1beta1::Coin as ProtoCoin;
use nibiru_std::proto::cosmos::{
    gov::v1 as gov, slashing::v1beta1 as slashing, staking::v1beta1 as staking,
};
use prost_types::Duration;

use crate::block::STAKING;
use crate::gov::GOV;
use crate::messages::{
    account, action, decode, json_coin, nil_number, object, parse_address,
    proto_int, valid_coins, Call, DISTRIBUTION, INVALID_CONTENT, SLASHING,
};
use crate::messages_gov::INVALID_SIGNER;
use crate::tx::go_json;

/// A decimal in units of 10^-18. Every decimal in these messages is at most 1,
/// so a number that does not fit becomes the largest and is refused as such.
pub(crate) type Decimal = i128;

pub(crate) const ONE: Decimal = 1_000_000_000_000_000_000;

/// The protobuf form, an integer. `None` is Go's nil: the text is empty.
pub(crate) fn proto_decimal(text: &str) -> wasm::Result<Option<Decimal>> {
    // Go reads up to 316 bits, more than `proto_int` does.
    let digits = text.strip_prefix(['-', '+']).unwrap_or(text);
    if !digits.starts_with('0') && digits.len() > 60 {
        if let Some(value) = integer(text) {
            return Ok(Some(value));
        }
    }
    Ok(proto_int(text)?.map(|Int { negative, abs }| {
        let value = Decimal::try_from(abs).unwrap_or(Decimal::MAX);
        if negative {
            -value
        } else {
            value
        }
    }))
}

/// An integer in base 10.
fn integer(text: &str) -> Option<Decimal> {
    let digits = text.strip_prefix(['-', '+']).unwrap_or(text);
    if digits.is_empty() || !digits.bytes().all(|c| c.is_ascii_digit()) {
        return None;
    }
    let value = digits.parse().unwrap_or(Decimal::MAX);
    Some(if text.starts_with('-') { -value } else { value })
}

/// Go's `LegacyNewDecFromStr`.
pub(crate) fn text_decimal(text: &str) -> Option<Decimal> {
    let (negative, text) = match text.strip_prefix('-') {
        Some(rest) => (true, rest),
        None => (false, text),
    };
    let (whole, fraction) = match text.split_once('.') {
        Some((whole, fraction)) if whole.is_empty() || fraction.is_empty() => {
            return None
        }
        Some(parts) => parts,
        None => (text, ""),
    };
    if whole.is_empty() || fraction.len() > 18 {
        return None;
    }
    // Go joins the parts and parses an integer, which may have its own sign.
    let value = integer(&format!("{whole}{fraction:0<18}"))?;
    Some(if negative { -value } else { value })
}

pub(crate) fn show(value: Decimal) -> String {
    let sign = if value < 0 { "-" } else { "" };
    let (value, one) = (value.unsigned_abs(), ONE.unsigned_abs());
    format!("{sign}{}.{:018}", value / one, value % one)
}

fn invalid(text: impl Into<String>) -> wasm::Error {
    wasm::Error::undefined(text)
}

/// The JSON of a decimal that must be from 0 to 1.
fn fraction(text: &str, name: &str) -> wasm::Result<String> {
    match proto_decimal(text)? {
        None => Err(invalid(format!("{name} cannot be nil: <nil>"))),
        Some(d) if d < 0 => {
            Err(invalid(format!("{name} cannot be negative: {}", show(d))))
        }
        Some(d) if d > ONE => {
            Err(invalid(format!("{name} too large: {}", show(d))))
        }
        Some(d) => Ok(go_json(&show(d))),
    }
}

/// The JSON of slashing's decimals, which nibiru-std has as bytes.
fn fraction_bytes(bytes: &[u8], name: &str) -> wasm::Result<String> {
    fraction(&String::from_utf8_lossy(bytes), name)
}

fn nanos(duration: &Option<Duration>) -> wasm::Result<i64> {
    let duration = duration.clone().unwrap_or_default();
    duration
        .seconds
        .checked_mul(1_000_000_000)
        .and_then(|nanos| nanos.checked_add(duration.nanos.into()))
        .ok_or_else(|| {
            nibiru_node_fees::sdk::tx_decode("duration out of range").into()
        })
}

fn positive_nanos(
    duration: &Option<Duration>,
    name: &str,
) -> wasm::Result<String> {
    match nanos(duration)? {
        nanos if nanos > 0 => Ok(go_json(&nanos.to_string())),
        nanos => Err(invalid(format!("{name} must be positive: {nanos}"))),
    }
}

fn coins_json(coins: &[Coin]) -> String {
    go_json(&coins.iter().map(json_coin).collect::<Vec<_>>())
}

/// Staking and slashing give the error of a bad authority no code.
fn plain_authority(text: &str) -> wasm::Result<Vec<u8>> {
    parse_address(text, "nibi")
        .map_err(|e| invalid(format!("invalid authority address: {e}")))
}

pub(crate) fn gov_address() -> String {
    encode_address(&module_address("gov"))
}

/// Makes the call fail, after its fee, unless governance signed it.
fn only_gov(call: Call, authority: &str) -> Call {
    let gov = gov_address();
    if authority == gov {
        return call;
    }
    let text = format!("invalid authority; expected {gov}, got {authority}");
    call.refused(INVALID_SIGNER.wrap(text))
}

mod distribution {
    use super::ProtoCoin;

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct Params {
        #[prost(string, tag = "1")]
        pub community_tax: String,
        #[prost(string, tag = "2")]
        pub base_proposer_reward: String,
        #[prost(string, tag = "3")]
        pub bonus_proposer_reward: String,
        #[prost(bool, tag = "4")]
        pub withdraw_addr_enabled: bool,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgUpdateParams {
        #[prost(string, tag = "1")]
        pub authority: String,
        #[prost(message, optional, tag = "2")]
        pub params: Option<Params>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgCommunityPoolSpend {
        #[prost(string, tag = "1")]
        pub authority: String,
        #[prost(string, tag = "2")]
        pub recipient: String,
        #[prost(message, repeated, tag = "3")]
        pub amount: Vec<ProtoCoin>,
    }
}

pub(crate) fn parse(msg: &AnyMsg) -> wasm::Result<Option<Call>> {
    const AUTHORITY: &str = "invalid authority address";
    Ok(Some(match msg.type_url.as_str() {
        "/cosmos.staking.v1beta1.MsgUpdateParams" => {
            let m: staking::MsgUpdateParams = decode(msg)?;
            let signer = plain_authority(&m.authority)?;
            let p = m.params.unwrap_or_default();
            let unbonding = positive_nanos(&p.unbonding_time, "unbonding time")?;
            if p.max_validators == 0 {
                return Err(invalid("max validators must be positive: 0"));
            }
            if p.max_entries == 0 {
                return Err(invalid("max entries must be positive: 0"));
            }
            if p.bond_denom.trim().is_empty() {
                return Err(invalid("bond denom cannot be blank"));
            }
            validate_denom(&p.bond_denom).map_err(invalid)?;
            let rate =
                fraction(&p.min_commission_rate, "minimum commission rate")?;
            let fields = [
                ("bond_denom", go_json(&p.bond_denom)),
                ("historical_entries", p.historical_entries.to_string()),
                ("max_entries", p.max_entries.to_string()),
                ("max_validators", p.max_validators.to_string()),
                ("min_commission_rate", rate),
                ("unbonding_time", unbonding),
            ];
            let json = action("update_params", &fields);
            only_gov(Call::new(STAKING, signer, json).by_sudo(), &m.authority)
        }
        "/cosmos.slashing.v1beta1.MsgUpdateParams" => {
            let m: slashing::MsgUpdateParams = decode(msg)?;
            let signer = plain_authority(&m.authority)?;
            let p = m.params.unwrap_or_default();
            if p.signed_blocks_window <= 0 {
                let window = p.signed_blocks_window;
                return Err(invalid(format!(
                    "signed blocks window must be positive: {window}"
                )));
            }
            let window = p.signed_blocks_window.to_string();
            let params = object(&[
                ("signed_blocks_window", go_json(&window)),
                (
                    "min_signed_per_window",
                    fraction_bytes(
                        &p.min_signed_per_window,
                        "min signed per window",
                    )?,
                ),
                (
                    "downtime_jail_duration_ns",
                    positive_nanos(
                        &p.downtime_jail_duration,
                        "downtime jail duration",
                    )?,
                ),
                (
                    "slash_fraction_double_sign",
                    fraction_bytes(
                        &p.slash_fraction_double_sign,
                        "double sign slash fraction",
                    )?,
                ),
                (
                    "slash_fraction_downtime",
                    fraction_bytes(
                        &p.slash_fraction_downtime,
                        "downtime slash fraction",
                    )?,
                ),
            ]);
            let json = action("update_params", &[("params", params)]);
            only_gov(Call::new(SLASHING, signer, json), &m.authority)
        }
        "/cosmos.distribution.v1beta1.MsgUpdateParams" => {
            let m: distribution::MsgUpdateParams = decode(msg)?;
            let p = m.params.unwrap_or_default();
            for old in [&p.base_proposer_reward, &p.bonus_proposer_reward] {
                if proto_decimal(old)?.unwrap_or_default() != 0 {
                    return Err(invalid(
                        "base and bonus proposer reward are deprecated \
                         fields and should not be used",
                    ));
                }
            }
            let signer = account(AUTHORITY, &m.authority)?;
            // The other modules give an absent decimal an error of its own.
            if p.community_tax.is_empty() {
                return Err(nil_number());
            }
            let params = object(&[
                (
                    "community_tax",
                    fraction(&p.community_tax, "community tax")?,
                ),
                ("withdraw_addr_enabled", p.withdraw_addr_enabled.to_string()),
            ]);
            let json = action("update_params", &[("params", params)]);
            only_gov(Call::new(DISTRIBUTION, signer, json), &m.authority)
        }
        "/cosmos.distribution.v1beta1.MsgCommunityPoolSpend" => {
            let m: distribution::MsgCommunityPoolSpend = decode(msg)?;
            let signer = account(AUTHORITY, &m.authority)?;
            let amount = valid_coins(&m.amount)?
                .ok_or_else(|| invalid("invalid coins to spend"))?;
            // Go reads the recipient only when it runs the message.
            let (to, refusal) = match parse_address(&m.recipient, "nibi") {
                Err(e) => (String::new(), Some(invalid(e))),
                Ok(address) => {
                    let blocked = check_recipient(&address, &m.recipient);
                    let refusal = blocked.err().map(|_| {
                        sdk::UNAUTHORIZED.wrap(format!(
                            "{} is not allowed to receive external funds",
                            m.recipient
                        ))
                    });
                    (bech32_address(&address), refusal)
                }
            };
            let fields =
                [("amount", coins_json(&amount)), ("recipient", go_json(&to))];
            let json = action("community_pool_spend", &fields);
            let mut call = Call::new(DISTRIBUTION, signer, json);
            if let Some(refusal) = refusal {
                call = call.refused(refusal);
            }
            only_gov(call, &m.authority)
        }
        "/cosmos.gov.v1.MsgUpdateParams" => {
            let m: gov::MsgUpdateParams = decode(msg)?;
            let signer = account(AUTHORITY, &m.authority)?;
            let json = gov_params(m.params.unwrap_or_default())?;
            // The contract checks the authority.
            Call::new(GOV, signer, action("update_params", &[("params", json)]))
        }
        "/cosmos.gov.v1.MsgExecLegacyContent" => {
            let m: gov::MsgExecLegacyContent = decode(msg)?;
            let signer = parse_address(&m.authority, "nibi").map_err(invalid)?;
            // shortcut: every old content is refused, where Go still has some
            // handlers. Add them when a proposal needs one.
            let text = "this node has no handlers for legacy content";
            let call = Call::new(GOV, signer, String::new());
            only_gov(call.refused(INVALID_CONTENT.wrap(text)), &m.authority)
        }
        _ => return Ok(None),
    }))
}

fn gov_params(p: gov::Params) -> wasm::Result<String> {
    let deposit = valid_coins(&p.min_deposit)?
        .filter(|coins| !coins.is_empty())
        .ok_or_else(|| invalid("invalid minimum deposit"))?;
    let ratio = |text: &str, name: &str, zero: bool| {
        let value = text_decimal(text)
            .ok_or_else(|| invalid(format!("invalid {name} string: {text}")))?;
        if value < 0 || (value == 0 && !zero) {
            return Err(invalid(format!("{name} must be positive: {text}")));
        }
        if value > ONE {
            return Err(invalid(format!("{name} too large: {text}")));
        }
        // Go passes the text on as it came.
        Ok(go_json(&text))
    };
    let deposit_period =
        positive_nanos(&p.max_deposit_period, "maximum deposit period")?;
    let quorum = ratio(&p.quorum, "quorum", true)?;
    let threshold = ratio(&p.threshold, "vote threshold", false)?;
    let veto = ratio(&p.veto_threshold, "veto threshold", false)?;
    let voting_period = positive_nanos(&p.voting_period, "voting period")?;
    let initial = ratio(
        &p.min_initial_deposit_ratio,
        "minimum initial deposit ratio",
        true,
    )?;
    Ok(object(&[
        ("min_deposit", coins_json(&deposit)),
        ("max_deposit_period_nanos", deposit_period),
        ("voting_period_nanos", voting_period),
        ("quorum", quorum),
        ("threshold", threshold),
        ("veto_threshold", veto),
        ("min_initial_deposit_ratio", initial),
        ("burn_vote_quorum", p.burn_vote_quorum.to_string()),
        (
            "burn_proposal_deposit_prevote",
            p.burn_proposal_deposit_prevote.to_string(),
        ),
        ("burn_vote_veto", p.burn_vote_veto.to_string()),
    ]))
}

#[cfg(test)]
mod tests {
    use prost::Message;

    use super::*;

    fn any(name: &str, msg: impl Message) -> AnyMsg {
        AnyMsg {
            type_url: format!("/cosmos.{name}"),
            value: msg.encode_to_vec(),
        }
    }

    #[test]
    fn decimals_read_and_print_like_go() {
        for (text, want) in [
            ("1", Some(ONE)),
            ("0.5", Some(ONE / 2)),
            ("-0.000000000000000001", Some(-1)),
            ("--1", Some(ONE)),
            ("0.0000000000000000001", None),
            (".5", None),
            ("5.", None),
            ("", None),
            ("1e3", None),
        ] {
            assert_eq!(text_decimal(text), want, "{text}");
        }
        assert_eq!(show(ONE / 20), "0.050000000000000000");
        assert_eq!(show(-1), "-0.000000000000000001");
        assert_eq!(proto_decimal("").unwrap(), None);
        assert_eq!(proto_decimal("500").unwrap(), Some(500));
        let huge = "9".repeat(60);
        assert_eq!(proto_decimal(&huge).unwrap(), Some(Decimal::MAX));
        assert_eq!(proto_decimal("-010").unwrap(), Some(-8));
        assert!(proto_decimal("0.5").is_err());
    }

    #[test]
    fn parameters_keep_the_field_order_of_go() {
        let authority = encode_address(&module_address("gov"));
        let seconds = |seconds| Some(Duration { seconds, nanos: 0 });
        let half = (ONE / 2).to_string();
        let msg = |authority: &str, window| slashing::MsgUpdateParams {
            authority: authority.into(),
            params: Some(slashing::Params {
                signed_blocks_window: window,
                min_signed_per_window: half.clone().into(),
                downtime_jail_duration: seconds(2),
                slash_fraction_double_sign: half.clone().into(),
                slash_fraction_downtime: half.clone().into(),
            }),
        };
        let name = "slashing.v1beta1.MsgUpdateParams";
        let call = parse(&any(name, msg(&authority, 9))).unwrap().unwrap();
        let half = "0.500000000000000000";
        let json = format!(
            r#"{{"update_params":{{"params":{{"signed_blocks_window":"9","min_signed_per_window":"{half}","downtime_jail_duration_ns":"2000000000","slash_fraction_double_sign":"{half}","slash_fraction_downtime":"{half}"}}}}}}"#
        );
        assert_eq!(call.json, json);
        assert!(call.refusal.is_none());
        // Another authority pays the fee and fails when the message runs.
        let other = encode_address(&[1; 20]);
        let call = parse(&any(name, msg(&other, 9))).unwrap().unwrap();
        let text = call.refusal.unwrap().to_string();
        assert!(text.contains("invalid authority; expected nibi1"), "{text}");
        assert!(parse(&any(name, msg(&authority, 0))).is_err());

        let msg = distribution::MsgUpdateParams {
            authority: authority.clone(),
            params: Some(distribution::Params {
                community_tax: (ONE / 2).to_string(),
                withdraw_addr_enabled: true,
                ..Default::default()
            }),
        };
        let call = parse(&any("distribution.v1beta1.MsgUpdateParams", msg));
        let json = format!(
            r#"{{"update_params":{{"params":{{"community_tax":"{half}","withdraw_addr_enabled":true}}}}}}"#
        );
        assert_eq!(call.unwrap().unwrap().json, json);
    }
}
