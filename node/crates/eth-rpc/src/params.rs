//! Reads the `params` of a request, as geth's RPC server and Go's
//! `evm/rpc` types do.

use alloy_primitives::{Address, Bytes, B256, U256};
use nibiru_search_evm::Filter;
use serde_json::Value;

use crate::error::{invalid_params, Result};

type Parsed<T> = std::result::Result<T, String>;

/// The positional arguments of a call.
pub struct Params<'a>(&'a [Value]);

impl<'a> Params<'a> {
    /// `max` is the number of arguments the method takes.
    pub fn new(params: &'a Value, max: usize) -> Result<Self> {
        let list = match params {
            Value::Null => &[],
            Value::Array(list) => list.as_slice(),
            _ => return Err(invalid_params("non-array args")),
        };
        if list.len() > max {
            return Err(invalid_params(format!(
                "too many arguments, want at most {max}"
            )));
        }
        Ok(Self(list))
    }

    /// An argument that may be null or left out.
    pub fn optional<T>(
        &self,
        i: usize,
        parse: impl Fn(&Value) -> Parsed<T>,
    ) -> Result<Option<T>> {
        match self.0.get(i) {
            None | Some(Value::Null) => Ok(None),
            Some(v) => parse(v).map(Some).map_err(|e| {
                invalid_params(format!("invalid argument {i}: {e}"))
            }),
        }
    }

    pub fn required<T>(
        &self,
        i: usize,
        parse: impl Fn(&Value) -> Parsed<T>,
    ) -> Result<T> {
        self.optional(i, parse)?.ok_or_else(|| {
            invalid_params(format!("missing value for required argument {i}"))
        })
    }
}

/// Any type with a serde form. As in Go, a member that is null is not there.
pub fn json<T: serde::de::DeserializeOwned>(v: &Value) -> Parsed<T> {
    fn strip(v: &mut Value) {
        match v {
            Value::Object(members) => {
                members.retain(|_, m| !m.is_null());
                members.values_mut().for_each(strip);
            }
            Value::Array(items) => items.iter_mut().for_each(strip),
            _ => {}
        }
    }
    let mut v = v.clone();
    strip(&mut v);
    T::deserialize(v).map_err(|e| e.to_string())
}

pub fn text(v: &Value) -> Parsed<&str> {
    v.as_str().ok_or_else(|| "expected a string".into())
}

fn digits(v: &Value) -> Parsed<&str> {
    let s = text(v)?;
    s.strip_prefix("0x")
        .or_else(|| s.strip_prefix("0X"))
        .ok_or_else(|| "hex string without 0x prefix".into())
}

pub fn bytes(v: &Value) -> Parsed<Bytes> {
    let bytes =
        alloy_primitives::hex::decode(digits(v)?).map_err(|e| e.to_string())?;
    Ok(bytes.into())
}

fn fixed<const N: usize>(v: &Value) -> Parsed<[u8; N]> {
    let bytes = bytes(v)?;
    bytes[..].try_into().map_err(|_| {
        format!(
            "hex string has length {}, want {} for common.{}",
            2 * bytes.len(),
            2 * N,
            if N == 20 { "Address" } else { "Hash" }
        )
    })
}

pub fn address(v: &Value) -> Parsed<Address> {
    fixed(v).map(Address::new)
}

pub fn hash(v: &Value) -> Parsed<B256> {
    fixed(v).map(B256::new)
}

pub fn quantity(v: &Value) -> Parsed<U256> {
    let digits = digits(v)?;
    if digits.is_empty() {
        return Err("empty hex string".into());
    }
    if digits.len() > 1 && digits.starts_with('0') {
        return Err("hex number with leading zero digits".into());
    }
    U256::from_str_radix(digits, 16).map_err(|e| e.to_string())
}

pub fn uint64(v: &Value) -> Parsed<u64> {
    quantity(v)?
        .try_into()
        .map_err(|_| "hex number > 64 bits".into())
}

/// A count or number that some clients send in decimal.
pub fn lenient_uint64(v: &Value) -> Parsed<u64> {
    match v {
        Value::String(s) if !s.starts_with("0x") && !s.starts_with("0X") => {
            s.parse().map_err(|_| format!("invalid number {s:?}"))
        }
        Value::Number(n) => {
            n.as_u64().ok_or_else(|| format!("invalid number {n}"))
        }
        _ => uint64(v),
    }
}

/// Which block a call reads. Blocks are final once committed, so `safe` and
/// `finalized` mean the newest one.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum BlockTag {
    Latest,
    /// The newest block, plus the mempool where a method counts it.
    Pending,
    Number(u64),
}

impl BlockTag {
    /// The height to read, or `None` for the newest. The first block is 1, so
    /// 0 and `earliest` mean that one.
    pub fn height(self) -> Option<u64> {
        match self {
            Self::Number(n) => Some(n.max(1)),
            _ => None,
        }
    }
}

pub fn block_tag(v: &Value) -> Parsed<BlockTag> {
    Ok(match v.as_str() {
        Some("latest" | "safe" | "finalized") => BlockTag::Latest,
        Some("pending") => BlockTag::Pending,
        Some("earliest") => BlockTag::Number(0),
        _ => BlockTag::Number(block_number(v)?),
    })
}

/// A height. The node counts them in `i64`.
pub fn block_number(v: &Value) -> Parsed<u64> {
    match lenient_uint64(v)? {
        n if n > i64::MAX as u64 => Err("block number larger than int64".into()),
        n => Ok(n),
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum BlockRef {
    Hash(B256),
    Tag(BlockTag),
}

/// A tag, a number, a hash, or an object that names one of the last two.
pub fn block_ref(v: &Value) -> Parsed<BlockRef> {
    let get = |name| v.get(name).filter(|v| !v.is_null());
    match (get("blockHash"), get("blockNumber")) {
        (Some(_), Some(_)) => Err("cannot specify both BlockHash and \
             BlockNumber, choose one or the other"
            .into()),
        (Some(h), None) => hash(h).map(BlockRef::Hash),
        (None, Some(n)) => block_tag(n).map(BlockRef::Tag),
        (None, None) if v.is_object() => {
            Err("types BlockHash and BlockNumber cannot be both nil".into())
        }
        _ if v.as_str().is_some_and(|s| s.len() == 66) => {
            hash(v).map(BlockRef::Hash)
        }
        _ => block_tag(v).map(BlockRef::Tag),
    }
}

/// The blocks a log query covers.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Blocks {
    Hash(B256),
    Range(BlockTag, BlockTag),
}

/// Most topics in one position, as in geth.
const MAX_ALTERNATIVES: usize = 1000;

pub fn log_query(v: &Value) -> Parsed<(Blocks, Filter)> {
    let fields = v.as_object().ok_or("filter is not an object")?;
    let get = |name: &str| fields.get(name).filter(|v| !v.is_null());
    let blocks = match (get("blockHash"), get("fromBlock"), get("toBlock")) {
        (Some(h), None, None) => Blocks::Hash(hash(h)?),
        (Some(_), ..) => {
            return Err("cannot specify both BlockHash and \
                        FromBlock/ToBlock, choose one or the other"
                .into())
        }
        (None, from, to) => {
            let tag = |v| Option::map_or(v, Ok(BlockTag::Latest), block_tag);
            Blocks::Range(tag(from)?, tag(to)?)
        }
    };
    let addresses = match get("address") {
        None => vec![],
        Some(Value::Array(list)) if list.len() > MAX_ALTERNATIVES => {
            return Err("exceed max addresses".into())
        }
        Some(Value::Array(list)) => {
            list.iter().map(fixed).collect::<Parsed<_>>()?
        }
        Some(one) => vec![fixed(one)?],
    };
    let topics = match get("topics") {
        None => vec![],
        Some(Value::Array(list)) if list.len() > 4 => {
            return Err("exceed max topics".into())
        }
        Some(Value::Array(list)) => {
            list.iter().map(topic).collect::<Parsed<_>>()?
        }
        Some(_) => return Err("invalid topic(s)".into()),
    };
    Ok((blocks, Filter { addresses, topics }))
}

/// The alternatives for one position. Empty means any topic.
fn topic(v: &Value) -> Parsed<Vec<[u8; 32]>> {
    match v {
        Value::Null => Ok(vec![]),
        Value::Array(any) if any.len() > MAX_ALTERNATIVES => {
            Err("exceed max topics".into())
        }
        Value::Array(any) if any.contains(&Value::Null) => Ok(vec![]),
        Value::Array(any) => any.iter().map(fixed).collect(),
        one => Ok(vec![fixed(one)?]),
    }
}

pub fn text_owned(v: &Value) -> Parsed<String> {
    text(v).map(String::from)
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn heights_and_tags() {
        let height = |v| block_tag(&v).map(BlockTag::height);
        // A query at height 0 reads the newest state, so 0 must become 1.
        for first in [json!("earliest"), json!("0x0"), json!(0), json!("0")] {
            assert_eq!(height(first), Ok(Some(1)));
        }
        for newest in ["latest", "pending", "safe", "finalized"] {
            assert_eq!(height(json!(newest)), Ok(None));
        }
        assert_eq!(
            height(json!("0x7fffffffffffffff")),
            Ok(Some(i64::MAX as u64))
        );
        for bad in [
            json!("0x8000000000000000"),
            json!(u64::MAX),
            json!("0xffffffffffffffffff"),
            json!(-1),
            json!(1.5),
            json!("12x"),
            json!(""),
            json!("0x"),
            json!({}),
        ] {
            assert!(height(bad.clone()).is_err(), "{bad}");
        }
    }

    #[test]
    fn block_references() {
        let hash = B256::repeat_byte(1);
        for by_hash in [json!(hash), json!({ "blockHash": hash })] {
            assert_eq!(block_ref(&by_hash), Ok(BlockRef::Hash(hash)));
        }
        assert_eq!(
            block_ref(&json!({"blockNumber": "0x5"})),
            Ok(BlockRef::Tag(BlockTag::Number(5)))
        );
        let both = json!({"blockNumber": "0x5", "blockHash": hash});
        assert!(block_ref(&both).is_err());
        assert!(block_ref(&json!({})).is_err());
    }

    #[test]
    fn null_members_are_missing() {
        let to = Address::repeat_byte(1);
        let args = json!({"to": to, "gas": null, "accessList": null});
        let args: crate::tx::CallArgs = json(&args).unwrap();
        assert_eq!((args.to, args.gas), (Some(to), None));
        // Go requires this one.
        let keys = json!({"accessList": [{"address": to, "storageKeys": null}]});
        assert!(json::<crate::tx::CallArgs>(&keys).is_err());
    }

    #[test]
    fn log_queries() {
        let word = format!("0x{}", "ab".repeat(32));
        let q = json!({"topics": [null, word, [word, word], [word, null], []]});
        assert!(log_query(&q).is_err(), "five topics");
        let q = json!({"topics": [null, word, [word, word], [word, null]]});
        let (blocks, filter) = log_query(&q).unwrap();
        assert_eq!(blocks, Blocks::Range(BlockTag::Latest, BlockTag::Latest));
        let sizes: Vec<_> = filter.topics.iter().map(Vec::len).collect();
        assert_eq!(sizes, [0, 1, 2, 0]);
        let many = vec![word; MAX_ALTERNATIVES + 1];
        assert!(log_query(&json!({ "topics": [many] })).is_err());
        assert!(log_query(&json!({ "address": "0x12" })).is_err());
    }
}
