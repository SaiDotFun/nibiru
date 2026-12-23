//! Schema-driven decoding, in the two passes Go makes: `check` is
//! `unknownproto.RejectUnknownFields`, and `Message::decode` accepts and
//! rejects what gogoproto's generated `Unmarshal` does.

use std::collections::BTreeMap;

use p256::elliptic_curve::sec1::FromEncodedPoint;

use crate::number;
use crate::schema::{schema, Custom, Field, Kind, MessageType};
use crate::wire::*;

const MAX_DEPTH: usize = 100;
/// Unknown fields numbered with this bit set are "non-critical".
const NON_CRITICAL: u32 = 1 << 10;
pub(crate) const ANY: &str = "google.protobuf.Any";

#[derive(Clone, Debug, PartialEq)]
pub(crate) enum Val {
    /// Any numeric kind: sign-extended integers, or the bits of a float.
    Num(u64),
    /// Strings, bytes and custom types, checked but still encoded.
    Bytes(Vec<u8>),
    Msg(Message),
    List(Vec<Val>),
}

/// A decoded message holding the fields that were present.
#[derive(Clone, Debug)]
pub(crate) struct Message {
    pub ty: &'static MessageType,
    pub fields: BTreeMap<u32, Val>,
}

impl PartialEq for Message {
    fn eq(&self, other: &Self) -> bool {
        self.ty.name == other.ty.name && self.fields == other.fields
    }
}

fn wire_matches(wire: u8, kind: Kind) -> bool {
    use Kind::*;
    match wire {
        VARINT => matches!(
            kind,
            Int32 | Int64 | Uint32 | Uint64 | Sint32 | Sint64 | Bool | Enum
        ),
        FIXED64 => matches!(kind, Fixed64 | Sfixed64 | Double),
        FIXED32 => matches!(kind, Fixed32 | Sfixed32 | Float),
        BYTES => !matches!(kind, Fixed32 | Sfixed32 | Float | Group),
        START_GROUP | END_GROUP => kind == Group,
        _ => false,
    }
}

/// Rejects unknown fields and mismatched wire types, looking inside nested
/// messages and `Any` values. Returns whether it skipped a non-critical
/// unknown field, which is an error unless `allow_non_critical` is set.
pub(crate) fn check(
    ty: &'static MessageType,
    mut b: &[u8],
    allow_non_critical: bool,
    depth: usize,
) -> Res<bool> {
    if depth > MAX_DEPTH {
        return Err("message is nested too deeply".into());
    }
    let mut skipped = false;
    while !b.is_empty() {
        let (num, wire, n) = consume_tag(b)?;
        let field = ty.field(num);
        match field {
            Some(f) if !wire_matches(wire, f.kind) => {
                return Err(format!(
                    "{}: field {num} has wire type {wire}",
                    ty.name
                ));
            }
            None if num & NON_CRITICAL == 0 || !allow_non_critical => {
                return Err(format!("{}: unknown field {num}", ty.name));
            }
            None => skipped = true,
            Some(_) => {}
        }
        b = &b[n..];
        let n = consume_value(num, wire, b)?;
        let value = &b[..n];
        b = &b[n..];
        let Some(f) = field.filter(|f| f.kind == Kind::Message) else {
            continue;
        };
        let (inner, _) = consume_bytes(value)?;
        let nested = schema().message(&f.message);
        skipped |= check(nested, inner, allow_non_critical, depth + 1)?;
        if f.message == ANY {
            let any = Message::decode(nested, inner, depth + 1)?;
            let url = any.text(1);
            let packed = schema()
                .resolve(&url)
                .ok_or_else(|| format!("unable to resolve type URL {url}"))?;
            skipped |=
                check(packed, any.bytes(2), allow_non_critical, depth + 1)?;
        }
    }
    Ok(skipped)
}

impl Message {
    pub fn decode(
        ty: &'static MessageType,
        b: &[u8],
        depth: usize,
    ) -> Res<Self> {
        let mut m = Self {
            ty,
            fields: BTreeMap::new(),
        };
        m.merge(b, depth)?;
        Ok(m)
    }

    fn merge(&mut self, b: &[u8], depth: usize) -> Res<()> {
        if depth > MAX_DEPTH {
            return Err("message is nested too deeply".into());
        }
        let mut at = 0;
        while at < b.len() {
            let (tag, n) = lax_varint(&b[at..])?;
            // Go keeps 32 bits of a field number.
            let (num, wire) = ((tag >> 3) as u32, (tag & 7) as u8);
            if num as i32 <= 0 || wire == END_GROUP {
                return Err(format!("{}: bad tag {tag}", self.ty.name));
            }
            let Some(f) = self.ty.field(num) else {
                at += lax_skip(&b[at..])?;
                continue;
            };
            at += n;
            at = match f.kind {
                Kind::String | Kind::Bytes | Kind::Message if wire == BYTES => {
                    let (value, n) = lax_bytes(&b[at..])?;
                    self.set_bytes(f, value, depth)?;
                    at + n
                }
                _ if wire == BYTES && f.repeated && f.kind.wire() != BYTES => {
                    let (len, n) = lax_varint(&b[at..])?;
                    at += n;
                    let end = usize::try_from(len)
                        .ok()
                        .and_then(|l| l.checked_add(at));
                    let end =
                        end.filter(|e| *e <= b.len()).ok_or("unexpected end")?;
                    // Like Go, let the last element run past the packed length.
                    while at < end {
                        let (v, n) = scalar(f.kind, &b[at..])?;
                        self.set(f, Val::Num(v));
                        at += n;
                    }
                    at
                }
                _ if wire == f.kind.wire() && wire != BYTES => {
                    let (v, n) = scalar(f.kind, &b[at..])?;
                    self.set(f, Val::Num(v));
                    at + n
                }
                _ => {
                    return Err(format!(
                        "{}: field {num} has wire type {wire}",
                        self.ty.name
                    ))
                }
            };
        }
        Ok(())
    }

    fn set(&mut self, f: &Field, v: Val) {
        if f.repeated {
            match self
                .fields
                .entry(f.num)
                .or_insert_with(|| Val::List(vec![]))
            {
                Val::List(list) => list.push(v),
                _ => unreachable!("repeated fields hold lists"),
            }
            return;
        }
        if f.oneof != 0 {
            for other in self.ty.fields.iter().filter(|o| o.oneof == f.oneof) {
                self.fields.remove(&other.num);
            }
        }
        self.fields.insert(f.num, v);
    }

    fn set_bytes(&mut self, f: &Field, value: &[u8], depth: usize) -> Res<()> {
        match f.custom {
            Some(Custom::Int) if !value.is_empty() => {
                number::parse_int(value).ok_or("invalid integer")?;
            }
            Some(Custom::Dec) if !value.is_empty() => {
                number::parse_dec(value).ok_or("invalid decimal")?;
            }
            // An empty value leaves a Go Int or Dec as it was.
            Some(Custom::Int | Custom::Dec) if !f.pointer && !f.repeated => {
                return Ok(())
            }
            Some(Custom::Time) => {
                timestamp(value)?;
            }
            Some(Custom::Duration) => {
                duration(value)?;
            }
            Some(Custom::Eip55) => {
                crate::address::eip55_bytes(value)
                    .ok_or("invalid EVM address encoding")?;
            }
            Some(Custom::P256) => check_p256(value)?,
            _ if f.kind == Kind::Message => {
                if !f.repeated && f.oneof == 0 {
                    if let Some(Val::Msg(m)) = self.fields.get_mut(&f.num) {
                        return m.merge(value, depth + 1);
                    }
                }
                let m = Self::decode(
                    schema().message(&f.message),
                    value,
                    depth + 1,
                )?;
                self.set(f, Val::Msg(m));
                return Ok(());
            }
            _ => {}
        }
        self.set(f, Val::Bytes(value.to_vec()));
        Ok(())
    }

    /// Writes strict protobuf. Fields that were sent as zero or empty stay.
    pub fn encode(&self) -> Res<Vec<u8>> {
        let mut out = vec![];
        for (num, v) in &self.fields {
            let f = self.ty.field(*num).expect("decoded fields are known");
            let one = std::slice::from_ref(v);
            for v in if let Val::List(l) = v { l } else { one } {
                put(&mut out, f, v)?;
            }
        }
        Ok(out)
    }

    /// Decodes every `Any` that Go unpacks and checks that its type implements
    /// the interface expected there.
    pub fn unpack(&self, depth: usize) -> Res<()> {
        for a in &self.ty.anys {
            for any in self.at(&a.path) {
                let Val::Msg(any) = any else { continue };
                let url = any.text(1);
                if url.is_empty() {
                    continue;
                }
                if !schema().interfaces[&a.iface].contains(&*url) {
                    return Err(format!(
                        "no concrete type registered for {url} as {}",
                        a.iface
                    ));
                }
                any.packed(depth + 1)?.unpack(depth + 1)?;
            }
        }
        Ok(())
    }

    /// Decodes the value of an `Any` that `check` has accepted.
    pub fn packed(&self, depth: usize) -> Res<Self> {
        let url = self.text(1);
        let ty = schema()
            .resolve(&url)
            .ok_or_else(|| format!("unable to resolve {url}"))?;
        Self::decode(ty, self.bytes(2), depth)
    }

    /// All values at a field path, going through lists.
    pub fn at(&self, path: &[u32]) -> Vec<&Val> {
        let Some((first, rest)) = path.split_first() else {
            return vec![];
        };
        let found = match self.fields.get(first) {
            None => return vec![],
            Some(Val::List(list)) => list.iter().collect(),
            Some(v) => vec![v],
        };
        if rest.is_empty() {
            return found;
        }
        let nested = found.into_iter().filter_map(|v| match v {
            Val::Msg(m) => Some(m),
            _ => None,
        });
        nested.flat_map(|m| m.at(rest)).collect()
    }

    pub fn num(&self, num: u32) -> u64 {
        match self.fields.get(&num) {
            Some(Val::Num(v)) => *v,
            _ => 0,
        }
    }

    pub fn bytes(&self, num: u32) -> &[u8] {
        match self.fields.get(&num) {
            Some(Val::Bytes(b)) => b,
            _ => &[],
        }
    }

    /// Text with each invalid byte replaced, as Go's JSON encoder does.
    pub fn text(&self, num: u32) -> String {
        crate::json::lossy(self.bytes(num))
    }

    pub fn msg(&self, num: u32) -> Option<&Message> {
        match self.fields.get(&num) {
            Some(Val::Msg(m)) => Some(m),
            _ => None,
        }
    }

    pub fn list(&self, num: u32) -> &[Val] {
        match self.fields.get(&num) {
            Some(Val::List(l)) => l,
            _ => &[],
        }
    }

    pub fn msgs(&self, num: u32) -> impl Iterator<Item = &Message> {
        self.list(num).iter().filter_map(|v| match v {
            Val::Msg(m) => Some(m),
            _ => None,
        })
    }
}

fn put(out: &mut Vec<u8>, f: &Field, v: &Val) -> Res<()> {
    let wire = f.kind.wire();
    match v {
        Val::Num(n) => {
            put_varint(out, u64::from(f.num) << 3 | u64::from(wire));
            match wire {
                FIXED64 => out.extend(n.to_le_bytes()),
                FIXED32 => out.extend((*n as u32).to_le_bytes()),
                _ if matches!(f.kind, Kind::Sint32 | Kind::Sint64) => {
                    let n = *n as i64;
                    put_varint(out, (n << 1 ^ n >> 63) as u64);
                }
                _ => put_varint(out, *n),
            }
        }
        // A time or duration, still as sent.
        Val::Bytes(b) if f.kind == Kind::Message => {
            let m = Message::decode(schema().message(&f.message), b, 0)?;
            put_bytes(out, f.num, &m.encode()?);
        }
        Val::Bytes(b) => put_bytes(out, f.num, b),
        Val::Msg(m) => put_bytes(out, f.num, &m.encode()?),
        Val::List(_) => unreachable!("lists do not nest"),
    }
    Ok(())
}

fn scalar(kind: Kind, b: &[u8]) -> Res<(u64, usize)> {
    use Kind::*;
    let fixed = |n: usize| -> Res<(u64, usize)> {
        let mut buf = [0; 8];
        buf[..n].copy_from_slice(b.get(..n).ok_or("unexpected end")?);
        Ok((u64::from_le_bytes(buf), n))
    };
    if matches!(kind, Fixed64 | Sfixed64 | Double) {
        return fixed(8);
    }
    if matches!(kind, Fixed32 | Float) {
        return fixed(4);
    }
    if kind == Sfixed32 {
        return fixed(4).map(|(v, n)| (v as i32 as u64, n));
    }
    let (v, n) = lax_varint(b)?;
    let v = match kind {
        Int32 | Enum => v as i32 as u64,
        Uint32 => u64::from(v as u32),
        Bool => u64::from(v != 0),
        Sint32 => {
            let v = v as u32;
            ((v >> 1) as i32 ^ -((v & 1) as i32)) as u64
        }
        Sint64 => (v >> 1) ^ (v & 1).wrapping_neg(),
        _ => v,
    };
    Ok((v, n))
}

/// Go's `elliptic.UnmarshalCompressed`. The prefix is checked here because the
/// library also knows other point forms.
fn check_p256(b: &[u8]) -> Res<()> {
    let point = (b.len() == 33 && matches!(b[0], 2 | 3))
        .then(|| p256::EncodedPoint::from_bytes(b).ok())
        .flatten()
        .and_then(|p| Option::from(p256::PublicKey::from_encoded_point(&p)));
    point
        .map(|_: p256::PublicKey| ())
        .ok_or_else(|| "invalid secp256r1 key".into())
}

fn seconds_and_nanos(name: &str, b: &[u8]) -> Res<(i64, i32)> {
    let m = Message::decode(schema().message(name), b, MAX_DEPTH)?;
    Ok((m.num(1) as i64, m.num(2) as i32))
}

pub(crate) fn timestamp(b: &[u8]) -> Res<(i64, i32)> {
    let (s, n) = seconds_and_nanos("google.protobuf.Timestamp", b)?;
    // Years 1 to 9999.
    if !(-62_135_596_800..253_402_300_800).contains(&s)
        || !(0..1_000_000_000).contains(&n)
    {
        return Err("timestamp out of range".into());
    }
    Ok((s, n))
}

/// Returns nanoseconds.
pub(crate) fn duration(b: &[u8]) -> Res<i64> {
    let (s, n) = seconds_and_nanos("google.protobuf.Duration", b)?;
    let mixed = (s < 0 && n > 0) || (s > 0 && n < 0);
    let total = s
        .checked_mul(1_000_000_000)
        .and_then(|t| t.checked_add(i64::from(n)));
    match total {
        Some(t) if n.abs() < 1_000_000_000 && !mixed => Ok(t),
        _ => Err("duration out of range".into()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn secp256r1_keys_need_a_compressed_prefix() {
        // The curve's generator.
        let mut key = hex::decode(
            "036b17d1f2e12c4247f8bce6e563a440f277037d812deb33a0f4a13945d898c296",
        )
        .unwrap();
        for prefix in 0..=6 {
            key[0] = prefix;
            let want = matches!(prefix, 2 | 3);
            assert_eq!(check_p256(&key).is_ok(), want, "prefix {prefix}");
        }
        assert!(check_p256(&key[..32]).is_err());
        assert!(check_p256(&[&[2][..], &[0xff; 32]].concat()).is_err());
    }

    #[test]
    fn nesting_stops_at_the_limit() {
        let ty = schema().message("cosmos.tx.v1beta1.ModeInfo");
        // Each round is a ModeInfo.Multi inside a ModeInfo, two levels.
        let nested = |rounds| {
            (0..rounds).fold(vec![], |inner: Vec<u8>, _| {
                let (mut multi, mut mode) = (vec![], vec![]);
                put_bytes(&mut multi, 2, &inner);
                put_bytes(&mut mode, 2, &multi);
                mode
            })
        };
        assert_eq!(check(ty, &nested(MAX_DEPTH / 2), false, 0), Ok(false));
        assert!(Message::decode(ty, &nested(MAX_DEPTH / 2), 0).is_ok());
        assert!(check(ty, &nested(MAX_DEPTH / 2 + 1), false, 0).is_err());
        assert!(Message::decode(ty, &nested(MAX_DEPTH / 2 + 1), 0).is_err());
    }
}
