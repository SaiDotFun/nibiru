//! The JSON of `bft/libs/json` for the consensus and application types, both
//! ways. Field order, `null` for empty bytes and 64-bit integers as strings are
//! part of the format.
//!
//! The application's responses use the names of `jsonpb` instead, and that
//! encoder writes every field.

use std::result::Result;

use base64::{prelude::BASE64_STANDARD, Engine};
use nibiru_bft_types::proto::{abci, crypto, p2p, types as pb, Duration};
use nibiru_bft_types::*;
use serde::de::Error as _;
use serde::{Deserialize, Deserializer, Serialize, Serializer};

/// A type with a JSON form in Go.
pub trait Json: Sized {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error>;
    fn read<'de, D: Deserializer<'de>>(d: D) -> Result<Self, D::Error>;
}

/// Makes a type with a [`Json`] form usable with serde.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Go<T>(pub T);

impl<T: Json> Serialize for Go<T> {
    fn serialize<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        self.0.write(s)
    }
}

impl<'de, T: Json> Deserialize<'de> for Go<T> {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        T::read(d).map(Self)
    }
}

/// For `#[serde(with = "go")]`.
pub mod go {
    use super::*;

    pub fn serialize<T: Json, S: Serializer>(
        value: &T,
        s: S,
    ) -> Result<S::Ok, S::Error> {
        value.write(s)
    }

    pub fn deserialize<'de, T: Json, D: Deserializer<'de>>(
        d: D,
    ) -> Result<T, D::Error> {
        T::read(d)
    }
}

/// For writing only.
impl<T: Json> Json for &T {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        (**self).write(s)
    }

    fn read<'de, D: Deserializer<'de>>(_: D) -> Result<Self, D::Error> {
        Err(D::Error::custom("a reference cannot be read"))
    }
}

/// An empty list is `[]`. See [`nullable`] for the lists where it is `null`.
impl<T: Json> Json for Vec<T> {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        s.collect_seq(self.iter().map(Go))
    }

    fn read<'de, D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        let list = Option::<Vec<Go<T>>>::deserialize(d)?;
        Ok(list.unwrap_or_default().into_iter().map(|v| v.0).collect())
    }
}

impl<T: Json> Json for Option<T> {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        self.as_ref().map(Go).serialize(s)
    }

    fn read<'de, D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        Ok(Option::<Go<T>>::deserialize(d)?.map(|v| v.0))
    }
}

impl<T: Json> Json for Box<T> {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        (**self).write(s)
    }

    fn read<'de, D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        T::read(d).map(Box::new)
    }
}

macro_rules! integers {
    ($($int:ty),*) => {$(
        impl Json for $int {
            fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
                s.collect_str(self)
            }

            fn read<'de, D: Deserializer<'de>>(
                d: D,
            ) -> Result<Self, D::Error> {
                let text = String::deserialize(d)?;
                text.parse().map_err(D::Error::custom)
            }
        }
    )*};
}
integers!(i64, u64, usize);

/// Writes an empty list as `null`.
pub mod nullable {
    use super::*;

    pub fn serialize<T: Json, S: Serializer>(
        list: &Vec<T>,
        s: S,
    ) -> Result<S::Ok, S::Error> {
        match list.is_empty() {
            true => s.serialize_none(),
            false => list.write(s),
        }
    }

    pub use super::go::deserialize;
}

/// `HexBytes` in Go.
pub mod hex_upper {
    use super::*;

    pub fn serialize<S: Serializer>(b: &Bytes, s: S) -> Result<S::Ok, S::Error> {
        s.serialize_str(&hex::encode_upper(b))
    }

    pub fn deserialize<'de, D: Deserializer<'de>>(
        d: D,
    ) -> Result<Bytes, D::Error> {
        let text = Option::<String>::deserialize(d)?.unwrap_or_default();
        hex::decode(text).map(Into::into).map_err(D::Error::custom)
    }
}

/// `[]byte` in Go. Empty bytes are `null`.
pub mod base64_bytes {
    use super::*;

    pub fn serialize<S: Serializer>(b: &Bytes, s: S) -> Result<S::Ok, S::Error> {
        match b.is_empty() {
            true => s.serialize_none(),
            false => s.serialize_str(&BASE64_STANDARD.encode(b)),
        }
    }

    pub fn deserialize<'de, D: Deserializer<'de>>(
        d: D,
    ) -> Result<Bytes, D::Error> {
        let text = Option::<String>::deserialize(d)?.unwrap_or_default();
        let bytes = BASE64_STANDARD.decode(text);
        bytes.map(Into::into).map_err(D::Error::custom)
    }
}

/// Bytes in a list, where empty ones are an empty string.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Base64(pub Bytes);

impl Serialize for Base64 {
    fn serialize<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        s.serialize_str(&BASE64_STANDARD.encode(&self.0))
    }
}

impl<'de> Deserialize<'de> for Base64 {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        base64_bytes::deserialize(d).map(Self)
    }
}

/// Bytes that Go holds in a string.
mod text {
    use super::*;

    pub fn serialize<S: Serializer>(b: &Bytes, s: S) -> Result<S::Ok, S::Error> {
        s.serialize_str(&String::from_utf8_lossy(b))
    }

    pub fn deserialize<'de, D: Deserializer<'de>>(
        d: D,
    ) -> Result<Bytes, D::Error> {
        String::deserialize(d).map(Into::into)
    }
}

/// An enum that Go writes as its number.
macro_rules! numbers {
    ($($kind:ty),*) => {$(
        impl Json for $kind {
            fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
                s.serialize_i32(*self as i32)
            }

            fn read<'de, D: Deserializer<'de>>(
                d: D,
            ) -> Result<Self, D::Error> {
                let number = i32::deserialize(d)?;
                number.try_into().map_err(D::Error::custom)
            }
        }
    )*};
}
numbers!(BlockIdFlag, VoteType);

const DAY: i64 = 86_400;

/// RFC 3339 in UTC, with as many decimals as needed.
impl Json for Time {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        // Days to a civil date, by Howard Hinnant's `civil_from_days`. Years
        // start in March there, and there is no time before year 1.
        let days = self.seconds().div_euclid(DAY) + 719_468;
        let rest = self.seconds().rem_euclid(DAY);
        let (era, doe) = (days / 146_097, days % 146_097);
        let yoe = (doe - doe / 1460 + doe / 36_524 - doe / 146_096) / 365;
        let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
        let mp = (5 * doy + 2) / 153;
        let day = doy - (153 * mp + 2) / 5 + 1;
        let month = if mp < 10 { mp + 3 } else { mp - 9 };
        let year = yoe + era * 400 + i64::from(month <= 2);
        let nanos = match self.nanos() {
            0 => String::new(),
            n => format!(".{n:09}").trim_end_matches('0').into(),
        };
        s.collect_str(&format_args!(
            "{year:04}-{month:02}-{day:02}T{:02}:{:02}:{:02}{nanos}Z",
            rest / 3600,
            rest / 60 % 60,
            rest % 60,
        ))
    }

    fn read<'de, D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        let text = String::deserialize(d)?;
        parse_time(&text)
            .ok_or_else(|| D::Error::custom(format!("invalid time {text:?}")))
    }
}

fn parse_time(text: &str) -> Option<Time> {
    parse_rfc3339(text).filter(|_| text.ends_with('Z'))
}

/// Reads a time in any zone, as Go's `time.Parse` does. Digits after the
/// nanoseconds are cut.
pub(crate) fn parse_rfc3339(text: &str) -> Option<Time> {
    let (date, rest) = text.split_once('T')?;
    let (time, offset) = match rest.strip_suffix('Z') {
        Some(time) => (time, 0),
        None => {
            let (time, zone) =
                rest.split_at_checked(rest.len().checked_sub(6)?)?;
            let sign = match zone.chars().next()? {
                '+' => 1,
                '-' => -1,
                _ => return None,
            };
            let [hours, minutes] = numbers(&zone[1..], ':', [2, 2])?;
            if hours > 24 || minutes > 60 {
                return None;
            }
            (time, sign * (hours * 3600 + minutes * 60))
        }
    };
    let (time, fraction) = time.split_once('.').unwrap_or((time, "0"));
    let [year, month, day] = numbers(date, '-', [4, 2, 2])?;
    let [hours, minutes, seconds] = numbers(time, ':', [2, 2, 2])?;
    let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
    let last_day = match month {
        2 => 28 + i64::from(leap),
        4 | 6 | 9 | 11 => 30,
        1..=12 => 31,
        _ => return None,
    };
    let valid = (1..=last_day).contains(&day)
        && hours < 24
        && minutes < 60
        && seconds < 60
        && !fraction.is_empty()
        && fraction.bytes().all(|b| b.is_ascii_digit());
    if !valid {
        return None;
    }
    // `days_from_civil`, the inverse of the above.
    let y = year - i64::from(month <= 2);
    let mp = (month + 9) % 12;
    let doy = (153 * mp + 2) / 5 + day - 1;
    let days =
        y * 365 + y.div_euclid(4) - y.div_euclid(100) + y.div_euclid(400) + doy
            - 719_468;
    let nanos = format!("{fraction:0<9}")[..9].parse().ok()?;
    let seconds = days * DAY + hours * 3600 + minutes * 60 + seconds - offset;
    Time::new(seconds, nanos).ok()
}

/// Numbers with exactly these counts of digits.
fn numbers<const N: usize>(
    text: &str,
    by: char,
    digits: [usize; N],
) -> Option<[i64; N]> {
    let parts: Vec<_> = text.split(by).collect();
    let mut found = [0; N];
    if parts.len() != N {
        return None;
    }
    for ((part, digits), found) in parts.iter().zip(digits).zip(&mut found) {
        if part.len() != digits || !part.bytes().all(|b| b.is_ascii_digit()) {
            return None;
        }
        *found = part.parse().ok()?;
    }
    Some(found)
}

/// Describes the JSON of a struct from another crate, with serde attributes.
macro_rules! json {
    ($($def:ident for $path:literal $target:ty {
        $($(#[$attr:meta])* $field:ident: $kind:ty,)*
    })*) => {$(
        #[derive(Serialize, Deserialize)]
        #[serde(remote = $path)]
        struct $def { $($(#[$attr])* $field: $kind,)* }

        impl Json for $target {
            fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
                $def::serialize(self, s)
            }

            fn read<'de, D: Deserializer<'de>>(
                d: D,
            ) -> Result<Self, D::Error> {
                $def::deserialize(d)
            }
        }
    )*};
}

json! {
    PartSetHeaderDef for "PartSetHeader" PartSetHeader {
        total: u32,
        #[serde(with = "hex_upper")] hash: Bytes,
    }
    BlockIdDef for "BlockId" BlockId {
        #[serde(with = "hex_upper")] hash: Bytes,
        #[serde(with = "go")] parts: PartSetHeader,
    }
    VersionDef for "Version" Version {
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        block: u64,
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        app: u64,
    }
    HeaderDef for "Header" Header {
        #[serde(with = "go")] version: Version,
        #[serde(with = "text")] chain_id: Bytes,
        #[serde(with = "go")] height: i64,
        #[serde(with = "go")] time: Time,
        #[serde(with = "go")] last_block_id: BlockId,
        #[serde(with = "hex_upper")] last_commit_hash: Bytes,
        #[serde(with = "hex_upper")] data_hash: Bytes,
        #[serde(with = "hex_upper")] validators_hash: Bytes,
        #[serde(with = "hex_upper")] next_validators_hash: Bytes,
        #[serde(with = "hex_upper")] consensus_hash: Bytes,
        #[serde(with = "hex_upper")] app_hash: Bytes,
        #[serde(with = "hex_upper")] last_results_hash: Bytes,
        #[serde(with = "hex_upper")] evidence_hash: Bytes,
        #[serde(with = "hex_upper")] proposer_address: Bytes,
    }
    CommitSigDef for "CommitSig" CommitSig {
        #[serde(with = "go", rename = "block_id_flag")] flag: BlockIdFlag,
        #[serde(with = "hex_upper")] validator_address: Bytes,
        #[serde(with = "go")] timestamp: Time,
        #[serde(with = "base64_bytes")] signature: Bytes,
    }
    CommitDef for "Commit" Commit {
        #[serde(with = "go")] height: i64,
        round: i32,
        #[serde(with = "go")] block_id: BlockId,
        #[serde(with = "go")] signatures: Vec<CommitSig>,
    }
    BlockMetaDef for "BlockMeta" BlockMeta {
        #[serde(with = "go")] block_id: BlockId,
        #[serde(with = "go")] block_size: i64,
        #[serde(with = "go")] header: Header,
        #[serde(with = "go")] num_txs: i64,
    }
    ValidatorDef for "Validator" Validator {
        #[serde(with = "hex_upper")] address: Bytes,
        #[serde(with = "go")] pub_key: PublicKey,
        #[serde(with = "go")] voting_power: i64,
        #[serde(with = "go")] proposer_priority: i64,
    }
    VoteDef for "Vote" Vote {
        #[serde(with = "go", rename = "type")] vote_type: VoteType,
        #[serde(with = "go")] height: i64,
        round: i32,
        #[serde(with = "go")] block_id: BlockId,
        #[serde(with = "go")] timestamp: Time,
        #[serde(with = "hex_upper")] validator_address: Bytes,
        validator_index: i32,
        #[serde(with = "base64_bytes")] signature: Bytes,
        #[serde(with = "base64_bytes", default)] extension: Bytes,
        #[serde(with = "base64_bytes", default)] extension_signature: Bytes,
    }
    SignedHeaderDef for "SignedHeader" SignedHeader {
        #[serde(with = "go")] header: Header,
        #[serde(with = "go")] commit: Commit,
    }
    LightBlockDef for "LightBlock" LightBlock {
        #[serde(with = "go")] signed_header: SignedHeader,
        #[serde(with = "go")] validator_set: ValidatorSet,
    }
    DuplicateVoteDef for "DuplicateVoteEvidence" DuplicateVoteEvidence {
        #[serde(with = "go")] vote_a: Vote,
        #[serde(with = "go")] vote_b: Vote,
        #[serde(with = "go", rename = "TotalVotingPower")]
        total_voting_power: i64,
        #[serde(with = "go", rename = "ValidatorPower")] validator_power: i64,
        #[serde(with = "go", rename = "Timestamp")] timestamp: Time,
    }
    LightClientAttackDef for "LightClientAttackEvidence"
        LightClientAttackEvidence
    {
        #[serde(with = "go", rename = "ConflictingBlock")]
        conflicting_block: LightBlock,
        #[serde(with = "go", rename = "CommonHeight")] common_height: i64,
        #[serde(with = "nullable", rename = "ByzantineValidators")]
        byzantine_validators: Vec<Validator>,
        #[serde(with = "go", rename = "TotalVotingPower")]
        total_voting_power: i64,
        #[serde(with = "go", rename = "Timestamp")] timestamp: Time,
    }
    ProtocolVersionDef for "p2p::ProtocolVersion" p2p::ProtocolVersion {
        #[serde(with = "go")] p2p: u64,
        #[serde(with = "go")] block: u64,
        #[serde(with = "go")] app: u64,
    }
    NodeInfoOtherDef for "p2p::DefaultNodeInfoOther"
        p2p::DefaultNodeInfoOther
    {
        tx_index: String,
        rpc_address: String,
    }
    NodeInfoDef for "p2p::DefaultNodeInfo" p2p::DefaultNodeInfo {
        #[serde(with = "go")] protocol_version: Option<p2p::ProtocolVersion>,
        #[serde(rename = "id")] default_node_id: String,
        listen_addr: String,
        network: String,
        version: String,
        #[serde(with = "hex_upper")] channels: Bytes,
        moniker: String,
        #[serde(with = "go")] other: Option<p2p::DefaultNodeInfoOther>,
    }
}

// The application's types.
json! {
    EventAttributeDef for "abci::EventAttribute" abci::EventAttribute {
        #[serde(default)] key: String,
        #[serde(default)] value: String,
        #[serde(default)] index: bool,
    }
    EventDef for "abci::Event" abci::Event {
        #[serde(default, skip_serializing_if = "String::is_empty")]
        r#type: String,
        #[serde(with = "go", default, skip_serializing_if = "Vec::is_empty")]
        attributes: Vec<abci::EventAttribute>,
    }
    ExecTxResultDef for "abci::ExecTxResult" abci::ExecTxResult {
        code: u32,
        #[serde(with = "base64_bytes")] data: Bytes,
        log: String,
        info: String,
        #[serde(with = "go")] gas_wanted: i64,
        #[serde(with = "go")] gas_used: i64,
        #[serde(with = "full_events")] events: Vec<abci::Event>,
        codespace: String,
    }
    CheckTxDef for "abci::ResponseCheckTx" abci::ResponseCheckTx {
        code: u32,
        #[serde(with = "base64_bytes")] data: Bytes,
        log: String,
        info: String,
        #[serde(with = "go")] gas_wanted: i64,
        #[serde(with = "go")] gas_used: i64,
        #[serde(with = "full_events")] events: Vec<abci::Event>,
        codespace: String,
        #[serde(with = "go")] priority: i64,
    }
    ProofOpDef for "crypto::ProofOp" crypto::ProofOp {
        r#type: String,
        #[serde(with = "base64_bytes")] key: Bytes,
        #[serde(with = "base64_bytes")] data: Bytes,
    }
    ProofOpsDef for "crypto::ProofOps" crypto::ProofOps {
        #[serde(with = "go")] ops: Vec<crypto::ProofOp>,
    }
    QueryDef for "abci::ResponseQuery" abci::ResponseQuery {
        code: u32,
        log: String,
        info: String,
        #[serde(with = "go")] index: i64,
        #[serde(with = "base64_bytes")] key: Bytes,
        #[serde(with = "base64_bytes")] value: Bytes,
        #[serde(with = "go", rename = "proofOps")]
        proof_ops: Option<crypto::ProofOps>,
        #[serde(with = "go")] height: i64,
        codespace: String,
    }
    CommitWaitDef for "abci::CommitWait" abci::CommitWait {
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        milliseconds: u64,
    }
    InfoDef for "abci::ResponseInfo" abci::ResponseInfo {
        #[serde(default, skip_serializing_if = "String::is_empty")]
        data: String,
        #[serde(default, skip_serializing_if = "String::is_empty")]
        version: String,
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        app_version: u64,
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        last_block_height: i64,
        #[serde(
            with = "base64_bytes",
            default,
            skip_serializing_if = "Bytes::is_empty"
        )]
        last_block_app_hash: Bytes,
        #[serde(with = "go", default, skip_serializing_if = "Option::is_none")]
        next_block_commit_wait: Option<abci::CommitWait>,
    }
    ValidatorUpdateDef for "abci::ValidatorUpdate" abci::ValidatorUpdate {
        #[serde(with = "go")] pub_key: Option<crypto::PublicKey>,
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        power: i64,
    }
    BlockUpdateDef for "pb::BlockParams" pb::BlockParams {
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        max_bytes: i64,
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        max_gas: i64,
    }
    EvidenceUpdateDef for "pb::EvidenceParams" pb::EvidenceParams {
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        max_age_num_blocks: i64,
        #[serde(with = "nanoseconds")] max_age_duration: Option<Duration>,
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        max_bytes: i64,
    }
    ValidatorParamsUpdateDef for "pb::ValidatorParams" pb::ValidatorParams {
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        pub_key_types: Vec<String>,
    }
    VersionUpdateDef for "pb::VersionParams" pb::VersionParams {
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        app: u64,
    }
    AbciUpdateDef for "pb::AbciParams" pb::AbciParams {
        #[serde(with = "go", default, skip_serializing_if = "zero")]
        vote_extensions_enable_height: i64,
    }
    ParamsUpdateDef for "pb::ConsensusParams" pb::ConsensusParams {
        #[serde(with = "go", default, skip_serializing_if = "Option::is_none")]
        block: Option<pb::BlockParams>,
        #[serde(with = "go", default, skip_serializing_if = "Option::is_none")]
        evidence: Option<pb::EvidenceParams>,
        #[serde(with = "go", default, skip_serializing_if = "Option::is_none")]
        validator: Option<pb::ValidatorParams>,
        #[serde(with = "go", default, skip_serializing_if = "Option::is_none")]
        version: Option<pb::VersionParams>,
        #[serde(with = "go", default, skip_serializing_if = "Option::is_none")]
        abci: Option<pb::AbciParams>,
    }
}

// As part of a subscription's message.
json! {
    FinalizeDef for "abci::ResponseFinalizeBlock"
        abci::ResponseFinalizeBlock
    {
        #[serde(with = "go", default, skip_serializing_if = "Vec::is_empty")]
        events: Vec<abci::Event>,
        #[serde(with = "go", default, skip_serializing_if = "Vec::is_empty")]
        tx_results: Vec<abci::ExecTxResult>,
        // The app gives an empty list, which the store would lose.
        #[serde(with = "go")]
        validator_updates: Vec<abci::ValidatorUpdate>,
        #[serde(with = "go", default, skip_serializing_if = "Option::is_none")]
        consensus_param_updates: Option<pb::ConsensusParams>,
        #[serde(
            with = "base64_bytes",
            default,
            skip_serializing_if = "Bytes::is_empty"
        )]
        app_hash: Bytes,
        #[serde(with = "go", default, skip_serializing_if = "Option::is_none")]
        next_block_commit_wait: Option<abci::CommitWait>,
    }
}

/// A transaction as a subscription sends it. Go leaves out empty fields there,
/// also in the result, unlike everywhere else.
#[derive(Serialize)]
pub struct LiveTxResult<'a> {
    #[serde(with = "go")]
    height: i64,
    #[serde(skip_serializing_if = "zero")]
    index: u32,
    #[serde(with = "base64_bytes", skip_serializing_if = "Bytes::is_empty")]
    tx: Bytes,
    result: LiveResult<'a>,
}

#[derive(Serialize)]
struct LiveResult<'a> {
    #[serde(skip_serializing_if = "zero")]
    code: u32,
    #[serde(with = "base64_bytes", skip_serializing_if = "Bytes::is_empty")]
    data: Bytes,
    #[serde(skip_serializing_if = "str::is_empty")]
    log: &'a str,
    #[serde(skip_serializing_if = "str::is_empty")]
    info: &'a str,
    #[serde(with = "go", skip_serializing_if = "zero")]
    gas_wanted: i64,
    #[serde(with = "go", skip_serializing_if = "zero")]
    gas_used: i64,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    events: Vec<Go<&'a abci::Event>>,
    #[serde(skip_serializing_if = "str::is_empty")]
    codespace: &'a str,
}

impl<'a> LiveTxResult<'a> {
    pub fn new(
        height: i64,
        index: u32,
        tx: &Bytes,
        result: &'a abci::ExecTxResult,
    ) -> Self {
        Self {
            height,
            index,
            tx: tx.clone(),
            result: LiveResult {
                code: result.code,
                data: result.data.clone(),
                log: &result.log,
                info: &result.info,
                gas_wanted: result.gas_wanted,
                gas_used: result.gas_used,
                events: result.events.iter().map(Go).collect(),
                codespace: &result.codespace,
            },
        }
    }
}

fn zero<T: Default + PartialEq>(value: &T) -> bool {
    *value == T::default()
}

/// Events inside another response, where `jsonpb` writes empty fields too.
mod full_events {
    use super::*;

    pub fn serialize<S: Serializer>(
        events: &[abci::Event],
        s: S,
    ) -> Result<S::Ok, S::Error> {
        #[derive(Serialize)]
        struct Full<'a> {
            r#type: &'a str,
            #[serde(with = "go")]
            attributes: &'a Vec<abci::EventAttribute>,
        }
        s.collect_seq(events.iter().map(|e| Full {
            r#type: &e.r#type,
            attributes: &e.attributes,
        }))
    }

    pub use super::go::deserialize;
}

mod nanoseconds {
    use super::*;

    pub fn serialize<S: Serializer>(
        d: &Option<Duration>,
        s: S,
    ) -> Result<S::Ok, S::Error> {
        let nanos = d.as_ref().map_or(0, |d| {
            i128::from(d.seconds) * 1_000_000_000 + i128::from(d.nanos)
        });
        s.collect_str(&nanos)
    }

    pub fn deserialize<'de, D: Deserializer<'de>>(
        d: D,
    ) -> Result<Option<Duration>, D::Error> {
        let nanos = i64::read(d)?;
        Ok(Some(Duration {
            seconds: nanos / 1_000_000_000,
            nanos: (nanos % 1_000_000_000) as i32,
        }))
    }
}

/// A value with the name of its type in the registry of `bft/libs/json`.
#[derive(Serialize, Deserialize)]
struct Tagged<T> {
    r#type: String,
    value: T,
}

const ED25519: &str = "tendermint/PubKeyEd25519";

impl Json for PublicKey {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        Tagged {
            r#type: ED25519.into(),
            value: BASE64_STANDARD.encode(self.0),
        }
        .serialize(s)
    }

    fn read<'de, D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        let key = Tagged::<Base64>::deserialize(d)?;
        if key.r#type != ED25519 {
            let why = format!("unsupported key type {:?}", key.r#type);
            return Err(D::Error::custom(why));
        }
        let bytes = key.value.0[..].try_into();
        bytes.map(PublicKey).map_err(D::Error::custom)
    }
}

/// The key of a validator update, which Go writes as a generated oneof.
impl Json for crypto::PublicKey {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        KeySum {
            sum: self.sum.clone().map(|sum| match sum {
                Sum::Ed25519(ed25519) => KeyKind::Ed25519 { ed25519 },
                Sum::Secp256k1(secp256k1) => KeyKind::Secp256k1 { secp256k1 },
                Sum::Mldsa65(mldsa65) => KeyKind::Mldsa65 { mldsa65 },
            }),
        }
        .serialize(s)
    }

    fn read<'de, D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        let sum = KeySum::deserialize(d)?.sum.map(|sum| match sum {
            KeyKind::Ed25519 { ed25519 } => Sum::Ed25519(ed25519),
            KeyKind::Secp256k1 { secp256k1 } => Sum::Secp256k1(secp256k1),
            KeyKind::Mldsa65 { mldsa65 } => Sum::Mldsa65(mldsa65),
        });
        Ok(Self { sum })
    }
}

use crypto::public_key::Sum;

#[derive(Serialize, Deserialize)]
struct KeySum {
    #[serde(rename = "Sum")]
    sum: Option<KeyKind>,
}

#[derive(Serialize, Deserialize)]
#[serde(tag = "type", content = "value")]
enum KeyKind {
    #[serde(rename = "tendermint.crypto.PublicKey_Ed25519")]
    Ed25519 {
        #[serde(with = "base64_bytes")]
        ed25519: Bytes,
    },
    #[serde(rename = "tendermint.crypto.PublicKey_Secp256K1")]
    Secp256k1 {
        #[serde(with = "base64_bytes")]
        secp256k1: Bytes,
    },
    #[serde(rename = "tendermint.crypto.PublicKey_Mldsa65")]
    Mldsa65 {
        #[serde(with = "base64_bytes")]
        mldsa65: Bytes,
    },
}

#[derive(Serialize, Deserialize)]
#[serde(remote = "Evidence", tag = "type", content = "value")]
enum EvidenceDef {
    #[serde(rename = "tendermint/DuplicateVoteEvidence", with = "go")]
    DuplicateVote(Box<DuplicateVoteEvidence>),
    #[serde(rename = "tendermint/LightClientAttackEvidence", with = "go")]
    LightClientAttack(Box<LightClientAttackEvidence>),
}

impl Json for Evidence {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        EvidenceDef::serialize(self, s)
    }

    fn read<'de, D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        EvidenceDef::deserialize(d)
    }
}

#[derive(Serialize, Deserialize)]
struct ValidatorSetJson {
    #[serde(with = "go")]
    validators: Vec<Validator>,
    #[serde(with = "go")]
    proposer: Option<Validator>,
}

impl Json for ValidatorSet {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        ValidatorSetJson {
            validators: self.validators().to_vec(),
            proposer: self.proposer().cloned(),
        }
        .serialize(s)
    }

    fn read<'de, D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        let set = ValidatorSetJson::deserialize(d)?;
        // The way to a set with a given proposer.
        pb::ValidatorSet {
            validators: set.validators.iter().map(Into::into).collect(),
            proposer: set.proposer.as_ref().map(Into::into),
            total_voting_power: 0,
        }
        .try_into()
        .map_err(D::Error::custom)
    }
}

#[derive(Serialize, Deserialize)]
struct BlockJson {
    #[serde(with = "go")]
    header: Header,
    data: Data,
    evidence: EvidenceData,
    #[serde(with = "go")]
    last_commit: Commit,
}

#[derive(Serialize, Deserialize)]
struct Data {
    txs: Option<Vec<Base64>>,
}

#[derive(Serialize, Deserialize)]
struct EvidenceData {
    #[serde(with = "go")]
    evidence: Vec<Evidence>,
}

impl Json for Block {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        BlockJson {
            header: self.header.clone(),
            data: Data {
                txs: Some(self.txs.iter().cloned().map(Base64).collect()),
            },
            evidence: EvidenceData {
                evidence: self.evidence.clone(),
            },
            last_commit: self.last_commit.clone(),
        }
        .serialize(s)
    }

    fn read<'de, D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        let block = BlockJson::deserialize(d)?;
        let txs = block.data.txs.unwrap_or_default();
        Ok(Self {
            header: block.header,
            txs: txs.into_iter().map(|tx| tx.0).collect(),
            evidence: block.evidence.evidence,
            last_commit: block.last_commit,
        })
    }
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct ParamsJson {
    block: BlockParamsJson,
    evidence: EvidenceParamsJson,
    validator: ValidatorParamsJson,
    version: VersionParamsJson,
    abci: AbciParamsJson,
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct BlockParamsJson {
    #[serde(with = "go")]
    max_bytes: i64,
    #[serde(with = "go")]
    max_gas: i64,
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct EvidenceParamsJson {
    #[serde(with = "go")]
    max_age_num_blocks: i64,
    #[serde(with = "go")]
    max_age_duration: i64,
    #[serde(with = "go")]
    max_bytes: i64,
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct ValidatorParamsJson {
    pub_key_types: Vec<String>,
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct VersionParamsJson {
    #[serde(with = "go")]
    app: u64,
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct AbciParamsJson {
    #[serde(with = "go")]
    vote_extensions_enable_height: i64,
}

impl Json for ConsensusParams {
    fn write<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        ParamsJson {
            block: BlockParamsJson {
                max_bytes: self.block.max_bytes,
                max_gas: self.block.max_gas,
            },
            evidence: EvidenceParamsJson {
                max_age_num_blocks: self.evidence.max_age_num_blocks,
                max_age_duration: self.evidence.max_age_nanos,
                max_bytes: self.evidence.max_bytes,
            },
            validator: ValidatorParamsJson {
                pub_key_types: self.pub_key_types.clone(),
            },
            version: VersionParamsJson {
                app: self.app_version,
            },
            abci: AbciParamsJson {
                vote_extensions_enable_height: self
                    .vote_extensions_enable_height,
            },
        }
        .serialize(s)
    }

    fn read<'de, D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        let params = ParamsJson::deserialize(d)?;
        Ok(Self {
            block: BlockParams {
                max_bytes: params.block.max_bytes,
                max_gas: params.block.max_gas,
            },
            evidence: EvidenceParams {
                max_age_num_blocks: params.evidence.max_age_num_blocks,
                max_age_nanos: params.evidence.max_age_duration,
                max_bytes: params.evidence.max_bytes,
            },
            pub_key_types: params.validator.pub_key_types,
            app_version: params.version.app,
            vote_extensions_enable_height: params
                .abci
                .vote_extensions_enable_height,
        })
    }
}

#[cfg(test)]
#[path = "json_test.rs"]
mod tests;
