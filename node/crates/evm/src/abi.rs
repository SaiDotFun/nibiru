//! The part of Solidity's ABI that Nibiru's precompiles use, with the checks
//! and error texts of `accounts/abi` in geth. Callers see these texts as
//! revert data.

use revm::primitives::{keccak256, Address, U256};

const WORD: usize = 32;

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum Type {
    Address,
    Bool,
    Uint64,
    Uint,
    String,
    Bytes,
    Slice(&'static Type),
    Tuple(&'static [Type]),
}

impl Type {
    /// Whether the argument is an offset to data after the heads. No method
    /// takes a tuple of static fields only.
    fn is_dynamic(self) -> bool {
        matches!(
            self,
            Type::String | Type::Bytes | Type::Slice(_) | Type::Tuple(_)
        )
    }
}

pub(crate) enum Value {
    Address(Address),
    Bool(bool),
    Uint(U256),
    String(String),
    Bytes(Vec<u8>),
    List(Vec<Value>),
}

impl Value {
    pub fn address(self) -> Address {
        if let Value::Address(a) = self {
            a
        } else {
            Address::ZERO
        }
    }
    pub fn uint(self) -> U256 {
        if let Value::Uint(u) = self {
            u
        } else {
            U256::ZERO
        }
    }
    pub fn string(self) -> String {
        if let Value::String(s) = self {
            s
        } else {
            String::new()
        }
    }
    pub fn bytes(self) -> Vec<u8> {
        if let Value::Bytes(b) = self {
            b
        } else {
            Vec::new()
        }
    }
    /// The elements of an array or the fields of a tuple.
    pub fn list(self) -> Vec<Value> {
        if let Value::List(l) = self {
            l
        } else {
            Vec::new()
        }
    }
}

pub(crate) fn selector(signature: &str) -> [u8; 4] {
    keccak256(signature)[..4].try_into().expect("4 of 32 bytes")
}

fn word(data: &[u8], at: usize) -> U256 {
    U256::from_be_slice(&data[at..at + WORD])
}

/// `Arguments.Unpack`.
pub(crate) fn decode(types: &[Type], data: &[u8]) -> Result<Vec<Value>, String> {
    if data.is_empty() && !types.is_empty() {
        return Err("abi: attempting to unmarshal an empty string while arguments are expected".into());
    }
    types
        .iter()
        .enumerate()
        .map(|(i, t)| decode_one(*t, data, i * WORD))
        .collect()
}

fn decode_one(t: Type, data: &[u8], at: usize) -> Result<Value, String> {
    let len = data.len();
    if at + WORD > len {
        return Err(format!(
            "abi: cannot marshal in to go type: length insufficient {len} require {}",
            at + WORD
        ));
    }
    let head = word(data, at);
    Ok(match t {
        Type::Address => Value::Address(Address::from_word(head.into())),
        Type::Uint => Value::Uint(head),
        Type::Uint64 if head.bit_len() > 64 => {
            return Err("abi: improperly encoded uint64 value".into())
        }
        Type::Uint64 => Value::Uint(head),
        Type::Bool => match head {
            U256::ZERO => Value::Bool(false),
            U256::ONE => Value::Bool(true),
            _ => return Err("abi: improperly encoded boolean value".into()),
        },
        // shortcut: bytes that are not UTF-8 become U+FFFD in error texts.
        // No valid address or denom has them, so only the text can differ.
        Type::String => {
            let (start, size) = tail(data, head)?;
            Value::String(
                String::from_utf8_lossy(&data[start..start + size]).into_owned(),
            )
        }
        Type::Bytes => {
            let (start, size) = tail(data, head)?;
            Value::Bytes(data[start..start + size].to_vec())
        }
        Type::Slice(element) => {
            let (start, count) = tail(data, head)?;
            let data = &data[start..];
            if count * WORD > data.len() {
                return Err(format!(
                    "abi: cannot marshal into go array: offset {} would go over slice boundary (len={})",
                    data.len(),
                    count * WORD
                ));
            }
            let items = (0..count).map(|i| decode_one(*element, data, i * WORD));
            Value::List(items.collect::<Result<_, _>>()?)
        }
        Type::Tuple(fields) => {
            if head > U256::from(len) {
                return Err(format!(
                    "abi: cannot marshal in to go slice: offset {head} would go over slice boundary (len={len})"
                ));
            }
            let data = &data[head.to::<usize>()..];
            let fields = fields
                .iter()
                .enumerate()
                .map(|(i, t)| decode_one(*t, data, i * WORD));
            Value::List(fields.collect::<Result<_, _>>()?)
        }
    })
}

/// Start and length of the data that an offset points to.
fn tail(data: &[u8], offset: U256) -> Result<(usize, usize), String> {
    let len = data.len();
    let (start, wraps) = offset.overflowing_add(U256::from(WORD));
    if wraps || start > U256::from(len) {
        // Go adds without a width limit: 2^256 plus what is left here.
        let start = if wraps {
            wrapped(start)
        } else {
            start.to_string()
        };
        return Err(format!(
            "abi: cannot marshal in to go slice: offset {start} would go over slice boundary (len={len})"
        ));
    }
    let start = start.to::<usize>();
    let size = word(data, start - WORD);
    let (end, wraps) = size.overflowing_add(U256::from(start));
    if wraps || end.bit_len() > 63 {
        let end = if wraps { wrapped(end) } else { end.to_string() };
        return Err(format!("abi: length larger than int64: {end}"));
    }
    if end > U256::from(len) {
        return Err(format!(
            "abi: cannot marshal in to go type: length insufficient {len} require {end}"
        ));
    }
    Ok((start, size.to()))
}

/// `2^256 + rest` in decimal.
fn wrapped(rest: U256) -> String {
    let max = revm::primitives::ruint::aliases::U512::from(U256::MAX);
    (max + revm::primitives::ruint::aliases::U512::from(rest)
        + revm::primitives::ruint::aliases::U512::from(1))
    .to_string()
}

/// `checkABIDecodeBudget`: each argument must own the bytes it points to, so
/// that repeated offsets cannot make decoding cost more than the input.
pub(crate) fn check_budget(types: &[Type], data: &[u8]) -> Result<(), String> {
    let mut budget = Budget(data.len());
    let ok = types
        .iter()
        .enumerate()
        .try_for_each(|(i, t)| budget.head(*t, data, i * WORD));
    ok.ok_or_else(|| "ABI arguments exceed the encoded input budget".into())
}

struct Budget(usize);

impl Budget {
    fn charge(&mut self, size: usize) -> Option<()> {
        self.0 = self.0.checked_sub(size)?;
        Some(())
    }

    fn head(&mut self, t: Type, data: &[u8], at: usize) -> Option<()> {
        data.get(at..at.checked_add(WORD)?)?;
        self.charge(WORD)?;
        if !t.is_dynamic() {
            return Some(());
        }
        let tail = data.get(usize::try_from(word(data, at)).ok()?..)?;
        if let Type::Tuple(fields) = t {
            return fields
                .iter()
                .enumerate()
                .try_for_each(|(i, t)| self.head(*t, tail, i * WORD));
        }
        tail.get(..WORD)?;
        let size = usize::try_from(word(tail, 0)).ok()?;
        let rest = &tail[WORD..];
        rest.get(..size)?;
        self.charge(WORD)?;
        let Type::Slice(element) = t else {
            return self.charge(size);
        };
        if size > rest.len() / WORD || size > self.0 / WORD {
            return None;
        }
        (0..size).try_for_each(|i| self.head(*element, rest, i * WORD))
    }
}

/// Encodes a call.
pub(crate) fn call(signature: &str, args: &[U256]) -> Vec<u8> {
    let mut out = selector(signature).to_vec();
    args.iter()
        .for_each(|a| out.extend(a.to_be_bytes::<WORD>()));
    out
}

pub(crate) fn uint(v: U256) -> Vec<u8> {
    v.to_be_bytes::<WORD>().to_vec()
}

pub(crate) fn addr(a: Address) -> U256 {
    a.into_word().into()
}

/// Length and padded bytes, without the offset word.
pub(crate) fn bytes_tail(s: &[u8]) -> Vec<u8> {
    let mut out = uint(U256::from(s.len()));
    out.extend_from_slice(s);
    out.resize(out.len().next_multiple_of(WORD), 0);
    out
}

/// A tuple `(address, string)`, without the offset word.
pub(crate) fn pair_tail(a: Address, s: &str) -> Vec<u8> {
    [
        uint(addr(a)),
        uint(U256::from(2 * WORD)),
        bytes_tail(s.as_bytes()),
    ]
    .concat()
}

/// Arguments whose tails follow the heads. `None` marks a tail.
pub(crate) fn encode(heads: &[Option<U256>], tails: &[Vec<u8>]) -> Vec<u8> {
    let mut offset = heads.len() * WORD;
    let mut next = tails.iter();
    let mut out = Vec::new();
    for head in heads {
        out.extend(uint(head.unwrap_or_else(|| {
            let at = U256::from(offset);
            offset += next.next().map_or(0, Vec::len);
            at
        })));
    }
    tails.iter().for_each(|t| out.extend_from_slice(t));
    out
}

/// `Error(string)`, what Solidity's `require` reverts with.
pub(crate) fn revert(reason: &str) -> Vec<u8> {
    [
        selector("Error(string)").to_vec(),
        encode(&[None], &[bytes_tail(reason.as_bytes())]),
    ]
    .concat()
}

/// `evm.NewRevertError`.
pub(crate) fn describe_revert(data: &[u8]) -> String {
    if data.is_empty() {
        return "execution reverted".into();
    }
    let reason = data.split_at_checked(4).and_then(|(id, args)| {
        if id == selector("Error(string)") {
            Some(decode(&[Type::String], args).ok()?.pop()?.string())
        } else if id == selector("Panic(uint256)") {
            let code = decode(&[Type::Uint], args).ok()?.pop()?.uint();
            Some(match u64::try_from(code) {
                Ok(0x00) => "generic panic".into(),
                Ok(0x01) => "assert(false)".into(),
                Ok(0x11) => "arithmetic underflow or overflow".into(),
                Ok(0x12) => "division or modulo by zero".into(),
                Ok(0x21) => "enum overflow".into(),
                Ok(0x22) => "invalid encoded storage byte array accessed".into(),
                Ok(0x31) => {
                    "out-of-bounds array access; popping on an empty array"
                        .into()
                }
                Ok(0x32) => "out-of-bounds access of an array or bytesN".into(),
                Ok(0x41) => "out of memory".into(),
                Ok(0x51) => "uninitialized function".into(),
                _ => format!("unknown panic code: {code:#x}"),
            })
        } else {
            None
        }
    });
    match reason {
        Some(r) => format!("execution reverted with reason \"{r}\""),
        None => format!(
            "execution reverted with undecodable reason (raw hex: {})",
            revm::primitives::hex::encode(data)
        ),
    }
}
