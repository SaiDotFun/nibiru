//! `SIGN_MODE_LEGACY_AMINO_JSON`: the JSON each message signs over, written
//! from the schema instead of one hand-written encoder per message.

use std::collections::BTreeMap;

use base64::prelude::{Engine, BASE64_STANDARD};
use nibiru_node_types::AnyMsg;

use crate::address::{checksummed, eip55_bytes};
use crate::error::{invalid_request, panicked, Result};
use crate::json;
use crate::message::{duration, timestamp, Message, Val, ANY};
use crate::number::{parse_dec, parse_int};
use crate::schema::{schema, Custom, Field, Kind};
use crate::types::{Coin, DecodedTx, Fee, SignerData, Tip};
use crate::wire::Res;

pub(crate) fn sign_bytes(
    tx: &DecodedTx,
    signer: &SignerData,
) -> Result<Vec<u8>> {
    if tx.has_unknown_non_criticals {
        return Err(invalid_request(
            "amino JSON cannot sign unknown non-critical fields",
        ));
    }
    if !tx.extension_options.is_empty()
        || !tx.non_critical_extension_options.is_empty()
    {
        return Err(invalid_request(
            "amino JSON does not support extension options",
        ));
    }
    if signer.address.is_empty() {
        return Err(invalid_request(
            "got empty address in SIGN_MODE_LEGACY_AMINO_JSON handler",
        ));
    }
    let tip = tx.tip.as_ref();
    // By convention the tipper signs over an empty fee.
    let empty = Fee::default();
    let fee = if tip.is_some_and(|t| t.tipper == signer.address) {
        &empty
    } else {
        tx.fee.as_ref().ok_or_else(|| panicked("missing fee"))?
    };

    // Keys are written in sorted order.
    let mut out = format!(
        r#"{{"account_number":"{}","chain_id":"#,
        signer.account_number
    )
    .into();
    json::put_str(&mut out, &signer.chain_id);
    out.extend(b",\"fee\":{\"amount\":");
    put_coins(&mut out, &fee.amount);
    out.extend(format!(r#","gas":"{}""#, fee.gas_limit).bytes());
    for (key, value) in
        [(",\"granter\":", &fee.granter), (",\"payer\":", &fee.payer)]
    {
        if !value.is_empty() {
            out.extend(key.bytes());
            json::put_str(&mut out, value);
        }
    }
    out.extend(b"},\"memo\":");
    json::put_str(&mut out, &json::lossy(&tx.memo));
    out.extend(b",\"msgs\":[");
    for (i, msg) in tx.messages.iter().enumerate() {
        if i > 0 {
            out.push(b',');
        }
        out.extend(message_sign_bytes(msg)?);
    }
    out.extend(format!(r#"],"sequence":"{}""#, signer.sequence).bytes());
    if tx.timeout_height != 0 {
        out.extend(
            format!(r#","timeout_height":"{}""#, tx.timeout_height).bytes(),
        );
    }
    if let Some(Tip { amount, tipper }) = tip {
        if tipper.is_empty() {
            return Err(panicked("tipper cannot be empty"));
        }
        out.extend(b",\"tip\":{\"amount\":");
        put_coins(&mut out, amount);
        out.extend(b",\"tipper\":");
        json::put_str(&mut out, tipper);
        out.push(b'}');
    }
    out.push(b'}');
    Ok(out)
}

fn put_coins(out: &mut Vec<u8>, coins: &[Coin]) {
    out.push(b'[');
    for (i, c) in coins.iter().enumerate() {
        if i > 0 {
            out.push(b',');
        }
        out.extend(
            format!(r#"{{"amount":"{}""#, c.amount.unwrap_or_default()).bytes(),
        );
        if !c.denom.is_empty() {
            out.extend(b",\"denom\":");
            json::put_str(out, &c.denom);
        }
        out.push(b'}');
    }
    out.push(b']');
}

/// `msg.GetSignBytes()`. Go panics where this returns an error.
fn message_sign_bytes(msg: &AnyMsg) -> Result<Vec<u8>> {
    let ty = schema()
        .resolve(&msg.type_url)
        .filter(|ty| !ty.codec.is_empty())
        .ok_or_else(|| {
            panicked(format!("{} has no amino sign bytes", msg.type_url))
        })?;
    let encode = || -> Res<Vec<u8>> {
        let m = Message::decode(ty, &msg.value, 0)?;
        let mut out = vec![];
        if ty.codec == "proto" {
            Encoder { names: None }.message(&mut out, &m)?;
        } else {
            let names = &schema().codecs[&ty.codec];
            Encoder { names: Some(names) }.registered(&mut out, &m)?;
        }
        json::sort(&out)
    };
    encode().map_err(panicked)
}

struct Encoder {
    /// Amino names by message type, or `None` to write protobuf JSON, which
    /// has no type wrappers and prints empty fields.
    names: Option<&'static BTreeMap<String, String>>,
}

impl Encoder {
    /// Writes a value the way amino writes one held in an interface.
    fn registered(&self, out: &mut Vec<u8>, m: &Message) -> Res<()> {
        let Some(name) = self.names.and_then(|names| names.get(&m.ty.name))
        else {
            return self.message(out, m);
        };
        out.extend(b"{\"type\":");
        json::put_str(out, name);
        out.extend(b",\"value\":");
        self.message(out, m)?;
        out.push(b'}');
        Ok(())
    }

    fn message(&self, out: &mut Vec<u8>, m: &Message) -> Res<()> {
        match &*m.ty.name {
            // Keys are written as bare base64.
            "cosmos.crypto.secp256k1.PubKey"
            | "cosmos.crypto.ed25519.PubKey"
            | "ethermint.crypto.v1.ethsecp256k1.PubKey" => {
                put_base64(out, m.fields.get(&1));
                return Ok(());
            }
            "cosmos.crypto.multisig.LegacyAminoPubKey" => {
                out.extend(
                    format!(r#"{{"threshold":"{}","pubkeys":["#, m.num(1))
                        .bytes(),
                );
                for (i, key) in m.msgs(2).enumerate() {
                    if i > 0 {
                        out.push(b',');
                    }
                    let key = key.packed(0)?;
                    if !self
                        .names
                        .is_some_and(|names| names.contains_key(&key.ty.name))
                    {
                        return Err(format!(
                            "{} has no amino name",
                            key.ty.name
                        ));
                    }
                    self.registered(out, &key)?;
                }
                out.extend(b"]}");
                return Ok(());
            }
            _ => {}
        }
        out.push(b'{');
        let mut first = true;
        for f in m.ty.fields.iter().filter(|f| f.name != "-") {
            let v = m.fields.get(&f.num);
            if f.oneof != 0 {
                // Write each oneof once, where its first member is.
                let mut group =
                    m.ty.fields.iter().filter(|o| o.oneof == f.oneof);
                if group.clone().next().is_some_and(|o| o.num == f.num) {
                    if !std::mem::take(&mut first) {
                        out.push(b',');
                    }
                    let set = group.find(|o| m.fields.contains_key(&o.num));
                    self.oneof(out, m, &f.group, set)?;
                }
                continue;
            }
            if v.is_none() && f.message == ANY && !f.repeated && !f.packed {
                return Err(format!("{} is not set", f.name));
            }
            if self.names.is_some() && f.omit_empty && is_empty(f, v) {
                continue;
            }
            if !std::mem::take(&mut first) {
                out.push(b',');
            }
            json::put_str(out, &f.name);
            out.push(b':');
            self.field(out, f, v)?;
        }
        out.push(b'}');
        Ok(())
    }

    /// Writes a oneof as an interface that holds a struct with one field. Go
    /// refuses an interface that the codec does not know, even if it is unset.
    fn oneof(
        &self,
        out: &mut Vec<u8>,
        m: &Message,
        group: &str,
        set: Option<&Field>,
    ) -> Res<()> {
        let name =
            |f: &Field| self.names?.get(&format!("{}#{}", m.ty.name, f.num));
        let mut members = m.ty.fields.iter().filter(|f| f.group == group);
        if !members.any(|f| name(f).is_some()) {
            return Err(format!("{}.{group} has no amino name", m.ty.name));
        }
        json::put_str(out, group);
        out.push(b':');
        let Some(f) = set else {
            out.extend(b"null");
            return Ok(());
        };
        let name =
            name(f).ok_or_else(|| format!("{} has no amino name", f.name))?;
        out.extend(b"{\"type\":");
        json::put_str(out, name);
        out.extend(b",\"value\":{");
        let v = m.fields.get(&f.num);
        if !(f.omit_empty && is_empty(f, v)) {
            json::put_str(out, &f.name);
            out.push(b':');
            self.field(out, f, v)?;
        }
        out.extend(b"}}");
        Ok(())
    }

    fn field(&self, out: &mut Vec<u8>, f: &Field, v: Option<&Val>) -> Res<()> {
        if !f.repeated {
            return self.value(out, f, v);
        }
        let Some(Val::List(items)) = v else {
            let empty = self.names.is_none() || f.custom == Some(Custom::Coins);
            out.extend(if empty { &b"[]"[..] } else { b"null" });
            return Ok(());
        };
        out.push(b'[');
        for (i, item) in items.iter().enumerate() {
            if i > 0 {
                out.push(b',');
            }
            self.value(out, f, Some(item))?;
        }
        out.push(b']');
        Ok(())
    }

    fn value(&self, out: &mut Vec<u8>, f: &Field, v: Option<&Val>) -> Res<()> {
        if v.is_none() && f.pointer {
            out.extend(b"null");
            return Ok(());
        }
        let num = if let Some(Val::Num(n)) = v { *n } else { 0 };
        let bytes: &[u8] = if let Some(Val::Bytes(b)) = v { b } else { &[] };
        match f.custom {
            Some(Custom::Int) => {
                let int = parse_int(bytes).unwrap_or_default();
                out.extend(format!("\"{int}\"").bytes());
            }
            Some(Custom::Dec) => match parse_dec(bytes) {
                Some(dec) => json::put_str(out, &dec),
                // A decimal that was never set, or was sent empty.
                None => out.extend(b"\"0\""),
            },
            Some(Custom::Time) => {
                let at = if v.is_some() {
                    timestamp(bytes)?
                } else {
                    (ZERO_TIME, 0)
                };
                json::put_str(out, &rfc3339(at));
            }
            Some(Custom::Duration) => {
                let nanos = if v.is_some() { duration(bytes)? } else { 0 };
                out.extend(format!("\"{nanos}\"").bytes());
            }
            Some(Custom::Eip55) => {
                let address = eip55_bytes(bytes).unwrap_or_default();
                json::put_str(out, &checksummed(&address));
            }
            // Written as it is, valid JSON or not. Sorting checks the result.
            Some(Custom::Raw) if v.is_some() => out.extend(bytes),
            Some(Custom::Raw) => out.extend(b"null"),
            Some(Custom::Access) => json::put_str(
                out,
                match num as i32 {
                    1 => "Nobody",
                    3 => "Everybody",
                    4 => "AnyOfAddresses",
                    _ => "Unspecified",
                },
            ),
            Some(Custom::P256) => put_base64(out, v),
            Some(Custom::Hex) => {
                let digits = bytes.iter().map(|b| format!("{b:02X}"));
                json::put_str(out, &digits.collect::<String>());
            }
            Some(Custom::Other) => {
                return Err(format!("no JSON encoder for {}", f.name))
            }
            Some(Custom::Pair | Custom::Coins) | None => match f.kind {
                Kind::String => json::put_str(out, &json::lossy(bytes)),
                Kind::Bytes => put_base64(out, v),
                Kind::Message => return self.nested(out, f, v),
                Kind::Bool => {
                    out.extend(if num == 0 { &b"false"[..] } else { b"true" })
                }
                Kind::Int64 | Kind::Sint64 | Kind::Sfixed64 => {
                    out.extend(format!("\"{}\"", num as i64).bytes());
                }
                Kind::Uint64 | Kind::Fixed64 => {
                    out.extend(format!("\"{num}\"").bytes())
                }
                Kind::Uint32 | Kind::Fixed32 => {
                    out.extend(num.to_string().bytes())
                }
                Kind::Enum if self.names.is_none() => {
                    return Err(format!("no enum names for {}", f.name));
                }
                Kind::Int32 | Kind::Sint32 | Kind::Sfixed32 | Kind::Enum => {
                    out.extend((num as i64).to_string().bytes());
                }
                Kind::Float | Kind::Double | Kind::Group => {
                    return Err(format!("amino cannot write field {}", f.name));
                }
            },
        }
        Ok(())
    }

    fn nested(&self, out: &mut Vec<u8>, f: &Field, v: Option<&Val>) -> Res<()> {
        let m = match v {
            Some(Val::Msg(m)) => m,
            _ => &Message {
                ty: schema().message(&f.message),
                fields: BTreeMap::new(),
            },
        };
        if f.packed {
            return Err(format!("{} was not unpacked", f.name));
        }
        if f.message == ANY {
            return self.registered(out, &m.packed(0)?);
        }
        self.message(out, m)
    }
}

fn put_base64(out: &mut Vec<u8>, v: Option<&Val>) {
    match v {
        Some(Val::Bytes(b)) => json::put_str(out, &BASE64_STANDARD.encode(b)),
        _ => out.extend(b"null"),
    }
}

/// Seconds from 1970 to Go's zero time, year 1.
const ZERO_TIME: i64 = -62_135_596_800;

/// go-amino's test for `omitempty`: equal to Go's zero value, or no elements.
fn is_empty(f: &Field, v: Option<&Val>) -> bool {
    let Some(v) = v else { return true };
    if f.pointer {
        return false;
    }
    match v {
        Val::Bytes(b) if b.is_empty() && f.custom != Some(Custom::Int) => {
            !matches!(f.custom, Some(Custom::Time)) // an empty Timestamp is 1970
        }
        _ => is_zero(f, v),
    }
}

/// Whether Go's `reflect.DeepEqual` finds the field equal to its zero value.
fn is_zero(f: &Field, v: &Val) -> bool {
    if f.pointer {
        return false;
    }
    match (v, f.custom) {
        (Val::Num(n), _) => *n == 0,
        (Val::List(_), _) => false,
        (Val::Msg(m), _) => {
            let zero = |(num, v): (&u32, &Val)| {
                m.ty.field(*num).is_some_and(|f| is_zero(f, v))
            };
            m.fields.iter().all(zero)
        }
        (Val::Bytes(b), Some(Custom::Time)) => {
            timestamp(b) == Ok((ZERO_TIME, 0))
        }
        (Val::Bytes(b), Some(Custom::Duration)) => duration(b) == Ok(0),
        (Val::Bytes(b), Some(Custom::Eip55)) => eip55_bytes(b) == Some([0; 20]),
        // A Go Int or Dec that was set points at a number, even at zero.
        (Val::Bytes(_), Some(Custom::Int | Custom::Dec | Custom::P256)) => false,
        // Empty bytes that were present are not nil.
        (Val::Bytes(b), _) => b.is_empty() && f.kind == Kind::String,
    }
}

/// Go's `time.RFC3339Nano` in UTC.
fn rfc3339((seconds, nanos): (i64, i32)) -> String {
    let (days, clock) = (seconds.div_euclid(86_400), seconds.rem_euclid(86_400));
    // Civil date from days since 1970, by eras of 400 years from March 1.
    let z = days + 719_468;
    let (era, day) = (z.div_euclid(146_097), z.rem_euclid(146_097));
    let year = (day - day / 1460 + day / 36_524 - day / 146_096) / 365;
    let day = day - (365 * year + year / 4 - year / 100);
    let month = (5 * day + 2) / 153;
    let d = day - (153 * month + 2) / 5 + 1;
    let m = if month < 10 { month + 3 } else { month - 9 };
    let y = year + era * 400 + i64::from(m <= 2);
    let (h, min, s) = (clock / 3600, clock / 60 % 60, clock % 60);
    let mut out = format!("{y:04}-{m:02}-{d:02}T{h:02}:{min:02}:{s:02}");
    if nanos != 0 {
        out += format!(".{nanos:09}").trim_end_matches('0');
    }
    out + "Z"
}
