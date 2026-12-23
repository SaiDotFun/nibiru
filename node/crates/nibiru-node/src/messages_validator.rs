//! The messages that create and change a validator.

use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_node_fees::{self as fees, U256};
use nibiru_node_types::AnyMsg;
use nibiru_node_wasm_host::{self as wasm, sdk, Code};
use nibiru_std::proto::cosmos::staking::v1beta1 as staking;
use prost::Message;

use crate::block::STAKING;
use crate::messages::{
    account, action, decode, json_coin, nil_number, object, operator, positive,
    positive_coin, proto_int, Call,
};
use crate::messages_params::{proto_decimal, show, Decimal, ONE};
use crate::tx::go_json;

const ED25519: &str = "/cosmos.crypto.ed25519.PubKey";

macro_rules! errors {
    ($($name:ident = $code:literal $text:literal;)*) => {$(
        const $name: Code =
            Code { codespace: "staking", code: $code, text: $text };
    )*};
}

errors! {
    KEY_NOT_SUPPORTED = 6 "validator pubkey type is not supported";
    NEGATIVE = 9 "commission must be positive";
    HUGE = 10 "commission cannot be more than 100%";
    ABOVE_MAX = 11 "commission cannot be more than the max rate";
    NEGATIVE_CHANGE = 13 "commission change rate must be positive";
    CHANGE_ABOVE_MAX = 14 "commission change rate cannot be more than the max rate";
    BELOW_MINIMUM = 16 "validator's self delegation must be greater than their minimum self delegation";
    NO_KEY = 39 "empty validator public key";
}

/// `google.protobuf.BytesValue` has the shape of a public key.
#[derive(Clone, PartialEq, prost::Message)]
struct PubKey {
    #[prost(bytes = "vec", tag = "1")]
    key: Vec<u8>,
}

/// The numbers that `MsgEditValidator` may leave out.
#[derive(Clone, PartialEq, prost::Message)]
struct OptionalNumbers {
    #[prost(string, optional, tag = "3")]
    commission_rate: Option<String>,
    #[prost(string, optional, tag = "4")]
    min_self_delegation: Option<String>,
}

fn invalid(text: &str) -> wasm::Error {
    sdk::INVALID_REQUEST.wrap(text.to_string())
}

fn description(d: &Option<staking::Description>) -> wasm::Result<String> {
    let d = d.clone().unwrap_or_default();
    if d == staking::Description::default() {
        return Err(invalid("empty description"));
    }
    Ok(object(&[
        ("details", go_json(&d.details)),
        ("identity", go_json(&d.identity)),
        ("moniker", go_json(&d.moniker)),
        ("security_contact", go_json(&d.security_contact)),
        ("website", go_json(&d.website)),
    ]))
}

fn commission(c: &Option<staking::CommissionRates>) -> wasm::Result<String> {
    let c = c.clone().unwrap_or_default();
    let rates = [&c.max_change_rate, &c.max_rate, &c.rate]
        .map(|text| proto_decimal(text));
    let [change, max, rate] = rates;
    let (change, max, rate) = (change?, max?, rate?);
    if (change, max, rate) == (None, None, None) {
        return Err(invalid("empty commission"));
    }
    // Go panics on an empty rate when its turn comes.
    let max = max.ok_or_else(nil_number)?;
    if max < 0 {
        return Err(NEGATIVE.error());
    }
    if max > ONE {
        return Err(HUGE.error());
    }
    let rate = rate.ok_or_else(nil_number)?;
    let refusal = match change {
        _ if rate < 0 => NEGATIVE,
        _ if rate > max => ABOVE_MAX,
        None => return Err(nil_number()),
        Some(change) if change < 0 => NEGATIVE_CHANGE,
        Some(change) if change > max => CHANGE_ABOVE_MAX,
        Some(change) => {
            let json = |rate: Decimal| go_json(&show(rate));
            return Ok(object(&[
                ("max_change_rate", json(change)),
                ("max_rate", json(max)),
                ("rate", json(rate)),
            ]));
        }
    };
    Err(refusal.error())
}

fn min_self_delegation(text: &str) -> wasm::Result<U256> {
    positive(proto_int(text)?)?.ok_or_else(|| {
        invalid("minimum self delegation must be a positive integer")
    })
}

pub(crate) fn parse(msg: &AnyMsg) -> wasm::Result<Option<Call>> {
    const VALIDATOR: &str = "invalid validator address";
    Ok(Some(match msg.type_url.as_str() {
        "/cosmos.staking.v1beta1.MsgCreateValidator" => {
            let m: staking::MsgCreateValidator = decode(msg)?;
            let delegator =
                account("invalid delegator address", &m.delegator_address)?;
            let signer = operator(VALIDATOR, &m.validator_address)?;
            if signer != delegator {
                return Err(invalid("validator address is invalid"));
            }
            let key = m.pubkey.as_ref().ok_or_else(|| NO_KEY.error())?;
            let value = positive_coin(&m.value, "invalid delegation amount")?;
            let description = description(&m.description)?;
            let commission = commission(&m.commission)?;
            let least = min_self_delegation(&m.min_self_delegation)?;
            if value.amount < least {
                return Err(BELOW_MINIMUM.error());
            }
            let pubkey = PubKey::decode(&key.value[..])
                .map_err(|e| fees::sdk::tx_decode(e.to_string()))?;
            let json = action(
                "create_validator",
                &[
                    ("commission", commission),
                    ("description", description),
                    ("min_self_delegation", go_json(&least.to_string())),
                    ("pubkey", go_json(&STANDARD.encode(pubkey.key))),
                    ("value", go_json(&json_coin(&value))),
                ],
            );
            let call = Call::new(STAKING, signer, json);
            // shortcut: Go also asks the consensus parameters, which have
            // always allowed ed25519 alone. Read them if that ever changes.
            if key.type_url == ED25519 {
                call
            } else {
                let name = match key.type_url.as_str() {
                    "/cosmos.crypto.secp256k1.PubKey" => "secp256k1",
                    other => other,
                };
                let text = format!("got: {name}, expected: [ed25519]");
                call.refused(KEY_NOT_SUPPORTED.wrap(text))
            }
        }
        "/cosmos.staking.v1beta1.MsgEditValidator" => {
            let m: staking::MsgEditValidator = decode(msg)?;
            let signer = operator(VALIDATOR, &m.validator_address)?;
            let description = description(&m.description)?;
            // Go panics on a number that is there but empty.
            let there: OptionalNumbers = decode(msg)?;
            let least = match there.min_self_delegation {
                None => "null".into(),
                Some(text) => go_json(&min_self_delegation(&text)?.to_string()),
            };
            let rate = match proto_decimal(&m.commission_rate)? {
                None if there.commission_rate.is_some() => {
                    return Err(nil_number())
                }
                None => "null".into(),
                Some(rate) if (0..=ONE).contains(&rate) => go_json(&show(rate)),
                Some(_) => {
                    return Err(invalid(
                        "commission rate must be between 0 and 1 (inclusive)",
                    ))
                }
            };
            let fields = [
                ("commission_rate", rate),
                ("description", description),
                ("min_self_delegation", least),
            ];
            Call::new(STAKING, signer, action("edit_validator", &fields))
        }
        _ => return Ok(None),
    }))
}

#[cfg(test)]
mod tests {
    use bech32::{Bech32, Hrp};
    use nibiru_node_wasm_host::encode_address;
    use nibiru_std::proto::cosmos::base::v1beta1::Coin;

    use super::*;

    fn message() -> staking::MsgCreateValidator {
        let rate = |hundredths: i128| (ONE / 100 * hundredths).to_string();
        let hrp = Hrp::parse_unchecked("nibivaloper");
        staking::MsgCreateValidator {
            description: Some(staking::Description {
                moniker: "a&b".into(),
                ..Default::default()
            }),
            commission: Some(staking::CommissionRates {
                rate: rate(5),
                max_rate: rate(20),
                max_change_rate: rate(1),
            }),
            min_self_delegation: "10".into(),
            delegator_address: encode_address(&[1; 20]),
            validator_address: bech32::encode::<Bech32>(hrp, &[1; 20]).unwrap(),
            pubkey: Some(prost_types::Any {
                type_url: ED25519.into(),
                value: PubKey { key: vec![7; 3] }.encode_to_vec(),
            }),
            value: Some(Coin {
                denom: "unibi".into(),
                amount: "10".into(),
            }),
        }
    }

    fn call(msg: &staking::MsgCreateValidator) -> wasm::Result<Call> {
        let msg = AnyMsg {
            type_url: "/cosmos.staking.v1beta1.MsgCreateValidator".into(),
            value: msg.encode_to_vec(),
        };
        parse(&msg).map(Option::unwrap)
    }

    #[test]
    fn a_new_validator_is_checked_like_in_go() {
        let json = r#"{"create_validator":{"commission":{"max_change_rate":"0.010000000000000000","max_rate":"0.200000000000000000","rate":"0.050000000000000000"},"description":{"details":"","identity":"","moniker":"a\u0026b","security_contact":"","website":""},"min_self_delegation":"10","pubkey":"BwcH","value":{"denom":"unibi","amount":"10"}}}"#;
        let created = call(&message()).unwrap();
        assert_eq!(created.json, json);
        assert!(created.refusal.is_none());

        let refused = |change: fn(&mut staking::MsgCreateValidator)| {
            let mut msg = message();
            change(&mut msg);
            match call(&msg).unwrap_err() {
                wasm::Error::Abci {
                    codespace, code, ..
                } => (codespace, code),
                other => panic!("{other}"),
            }
        };
        let staking = |code| ("staking".to_string(), code);
        assert_eq!(refused(|m| m.pubkey = None), staking(39));
        let below = refused(|m| m.min_self_delegation = "11".into());
        assert_eq!(below, staking(16));
        let above = refused(|m| {
            m.commission.as_mut().unwrap().rate = ONE.to_string();
        });
        assert_eq!(above, staking(11));
        let empty = refused(|m| m.description = None);
        assert_eq!(empty, ("sdk".to_string(), 18));

        // The fee is paid before Go looks at the type of the key.
        let mut msg = message();
        msg.pubkey.as_mut().unwrap().type_url =
            "/cosmos.crypto.secp256k1.PubKey".into();
        let refusal = call(&msg).unwrap().refusal.unwrap().to_string();
        assert!(refusal.starts_with("got: secp256k1, expected"), "{refusal}");
    }
}
