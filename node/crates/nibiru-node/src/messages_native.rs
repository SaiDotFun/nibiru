//! The parameter messages of auth and bank, which only governance may send, and
//! submitted evidence, which no Go node has ever accepted.

use nibiru_node_fees::{module_address, validate_denom, GasKv};
use nibiru_node_store::store_key;
use nibiru_node_types::{AnyMsg, ExecResult, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{self as wasm, encode_address, sdk, Code};
use nibiru_std::proto::cosmos::{auth::v1beta1 as auth, bank::v1beta1 as bank};
use prost::Message;
use sha2::{Digest, Sha256};

use crate::messages::{account, decode, parse_address};
use crate::messages_gov::INVALID_SIGNER;

const KNOWN_EVIDENCE: Code = Code {
    codespace: "evidence",
    code: 5,
    text: "evidence already exists",
};

/// Messages of `cosmos.evidence.v1beta1`, which nibiru-std does not export.
mod evidence {
    use prost_types::{Any, Timestamp};

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgSubmitEvidence {
        #[prost(string, tag = "1")]
        pub submitter: String,
        #[prost(message, optional, tag = "2")]
        pub evidence: Option<Any>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct Equivocation {
        #[prost(int64, tag = "1")]
        pub height: i64,
        #[prost(message, optional, tag = "2")]
        pub time: Option<Timestamp>,
        #[prost(int64, tag = "3")]
        pub power: i64,
        #[prost(string, tag = "4")]
        pub consensus_address: String,
    }
}

/// A checked message.
#[derive(Debug, PartialEq)]
enum Native {
    /// What governance writes, in Go's order. `None` deletes the record.
    Parameters {
        authority: String,
        records: Vec<(Vec<u8>, Option<Vec<u8>>)>,
    },
    /// The hash of the evidence.
    Evidence([u8; 32]),
}

fn invalid(text: impl Into<String>) -> wasm::Error {
    wasm::Error::undefined(text)
}

/// Whether coins of a denom can be sent. Go encodes a protobuf `BoolValue`.
fn send_enabled(entry: &bank::SendEnabled) -> (Vec<u8>, Option<Vec<u8>>) {
    let value = if entry.enabled { vec![8, 1] } else { vec![] };
    (send_enabled_key(&entry.denom), Some(value))
}

fn send_enabled_key(denom: &str) -> Vec<u8> {
    store_key("bank", &[&[4], denom.as_bytes()].concat())
}

/// Refuses what Go's `ValidateBasic` refuses, and returns whether this module
/// has the message.
pub(crate) fn validate(msg: &AnyMsg) -> wasm::Result<bool> {
    Ok(parse(msg)?.is_some())
}

fn parse(msg: &AnyMsg) -> wasm::Result<Option<Native>> {
    Ok(Some(match msg.type_url.as_str() {
        "/cosmos.auth.v1beta1.MsgUpdateParams" => {
            let m: auth::MsgUpdateParams = decode(msg)?;
            parse_address(&m.authority, "nibi").map_err(|e| {
                invalid(format!("invalid authority address: {e}"))
            })?;
            let p = m.params.unwrap_or_default();
            for (name, value) in [
                ("tx signature limit", p.tx_sig_limit),
                (
                    "ED25519 signature verification cost",
                    p.sig_verify_cost_ed25519,
                ),
                (
                    "SECK256k1 signature verification cost",
                    p.sig_verify_cost_secp256k1,
                ),
                ("max memo characters", p.max_memo_characters),
                ("tx size cost per byte", p.tx_size_cost_per_byte),
            ] {
                if value == 0 {
                    return Err(invalid(format!("invalid {name}: 0")));
                }
            }
            let record = (store_key("acc", &[0]), Some(p.encode_to_vec()));
            Native::Parameters {
                authority: m.authority,
                records: vec![record],
            }
        }
        "/cosmos.bank.v1beta1.MsgUpdateParams" => {
            let m: bank::MsgUpdateParams = decode(msg)?;
            let p = m.params.unwrap_or_default();
            #[allow(deprecated)]
            if !p.send_enabled.is_empty() {
                return Err(invalid(
                    "use of send_enabled in params is no longer supported",
                ));
            }
            let record = (store_key("bank", &[5]), Some(p.encode_to_vec()));
            Native::Parameters {
                authority: m.authority,
                records: vec![record],
            }
        }
        "/cosmos.bank.v1beta1.MsgSetSendEnabled" => {
            let m: bank::MsgSetSendEnabled = decode(msg)?;
            if !m.authority.is_empty() {
                account("invalid authority address", &m.authority)?;
            }
            let entries = &m.send_enabled;
            for (i, entry) in entries.iter().enumerate() {
                let denom = &entry.denom;
                if entries[..i].iter().any(|e| e.denom == *denom) {
                    return Err(sdk::INVALID_REQUEST.wrap(format!(
                        "duplicate denom entries found for {denom:?}"
                    )));
                }
                validate_denom(denom).map_err(|e| {
                    sdk::INVALID_REQUEST.wrap(format!(
                        "invalid SendEnabled denom {denom:?}: {e}"
                    ))
                })?;
            }
            for denom in &m.use_default_for {
                validate_denom(denom).map_err(|e| {
                    sdk::INVALID_REQUEST.wrap(format!(
                        "invalid UseDefaultFor denom {denom:?}: {e}"
                    ))
                })?;
            }
            let removed = m.use_default_for.iter();
            let removed = removed.map(|denom| (send_enabled_key(denom), None));
            Native::Parameters {
                records: entries
                    .iter()
                    .map(send_enabled)
                    .chain(removed)
                    .collect(),
                authority: m.authority,
            }
        }
        "/cosmos.evidence.v1beta1.MsgSubmitEvidence" => {
            let m: evidence::MsgSubmitEvidence = decode(msg)?;
            account("invalid submitter address", &m.submitter)?;
            // Go looks into the absent value before it checks for one.
            let evidence = m.evidence.ok_or_else(|| {
                nibiru_node_fees::sdk::panicked("nil pointer dereference")
            })?;
            // Go decodes only this type.
            let e = evidence::Equivocation::decode(&evidence.value[..])
                .map_err(|e| nibiru_node_fees::sdk::tx_decode(e.to_string()))?;
            // An absent time is Go's zero time, which is before 1970.
            let seconds = e.time.as_ref().map_or(-1, |time| time.seconds);
            for (name, value) in [
                ("time", seconds),
                ("height", e.height),
                ("validator power", e.power),
            ] {
                if value < 1 {
                    let text = format!("invalid equivocation {name}: {value}");
                    return Err(invalid(text));
                }
            }
            if e.consensus_address.is_empty() {
                return Err(invalid(
                    "invalid equivocation validator consensus address: ",
                ));
            }
            Native::Evidence(Sha256::digest(e.encode_to_vec()).into())
        }
        _ => return Ok(None),
    }))
}

/// Runs a message whose signer was checked. `None` is a message of another
/// module. After an error nothing is written, and the gas is used.
pub(crate) fn run(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    msg: &AnyMsg,
) -> wasm::Result<Option<ExecResult>> {
    let Some(native) = parse(msg)? else {
        return Ok(None);
    };
    let before = gas.used();
    let store = &mut GasKv::new(store, gas);
    match native {
        Native::Parameters { authority, records } => {
            let gov = encode_address(&module_address("gov"));
            if authority != gov {
                return Err(INVALID_SIGNER.wrap(format!(
                    "invalid authority; expected {gov}, got {authority}"
                )));
            }
            for (key, value) in records {
                match value {
                    Some(value) => store.set(&key, &value)?,
                    None => store.delete(&key)?,
                }
            }
        }
        Native::Evidence(hash) => {
            let key = store_key("evidence", &[&[0], &hash[..]].concat());
            if store.get(&key)?.is_some() {
                return Err(KNOWN_EVIDENCE.wrap(hex::encode_upper(hash)));
            }
            // The app never gave the module a router, so Go panics here.
            // Evidence reaches x-slashing from consensus, not from a message.
            let text = "nil pointer dereference: no evidence router";
            return Err(nibiru_node_fees::sdk::panicked(text).into());
        }
    }
    Ok(Some(ExecResult {
        data: vec![],
        events: vec![],
        gas_used: gas.used() - before,
    }))
}

#[cfg(test)]
#[path = "messages_native_test.rs"]
mod tests;
