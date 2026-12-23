//! JSON exchanged with contracts. Contracts pay gas per byte they parse, so
//! output must match Go's `encoding/json`. Module `gojson` reads the input.

use nibiru_std::cw::Binary;
use serde::{Serialize, Serializer};

use crate::error::{self, wasm};
use crate::gojson::{
    self, names, object, Bytes, Decode, DecodeError, Fresh, QuotedU64, Raw,
};

/// Serializes like Go, which also escapes HTML and two line separators.
/// These characters only occur inside JSON strings.
pub fn to_json(value: &impl Serialize) -> Vec<u8> {
    let json = serde_json::to_string(value).expect("plain data serializes");
    if !json.contains(['<', '>', '&', '\u{2028}', '\u{2029}']) {
        return json.into_bytes();
    }
    json.replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('&', "\\u0026")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029")
        .into_bytes()
}

// Arguments

#[derive(Serialize)]
pub struct Env<'a> {
    pub block: BlockInfo<'a>,
    pub transaction: Option<TransactionInfo>,
    pub contract: ContractAddress,
}

#[derive(Serialize)]
pub struct BlockInfo<'a> {
    pub height: u64,
    pub time: String,
    pub chain_id: &'a str,
}

#[derive(Serialize)]
pub struct TransactionInfo {
    pub index: u32,
}

#[derive(Serialize)]
pub struct ContractAddress {
    pub address: String,
}

#[derive(Serialize)]
pub struct MessageInfo {
    pub sender: String,
    pub funds: Vec<Coin>,
}

#[derive(Serialize)]
pub struct Reply {
    pub id: u64,
    pub result: ReplyResult,
}

#[derive(Serialize)]
pub struct ReplyResult {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ok: Option<ReplyOk>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
}

#[derive(Serialize)]
pub struct ReplyOk {
    pub events: Vec<Event>,
    #[serde(skip_serializing_if = "no_data")]
    pub data: Binary,
}

fn no_data(data: &Binary) -> bool {
    data.is_empty()
}

// Results

/// `{"ok": T}` or `{"error": "text"}`.
pub struct Outcome<T> {
    pub ok: Option<T>,
    pub error: String,
}

impl<T> Default for Outcome<T> {
    fn default() -> Self {
        Self {
            ok: None,
            error: String::new(),
        }
    }
}

impl<T: Decode> Decode for Outcome<T> {
    fn decode(&mut self, json: &str) -> Result<(), DecodeError> {
        gojson::decode_fields::<Self>(json, &["ok", "error"], |field, value| {
            match field {
                0 => self.ok.decode(value),
                _ => self.error.decode(value),
            }
        })
    }

    fn go_type() -> String {
        if T::go_type() == Bytes::go_type() {
            "wvm.QueryResponse".into()
        } else {
            "wvm.ContractResult".into()
        }
    }
}

names! { ReplyOn, "invalid reply_on value" {
    "always" => Always = 1,
    "success" => Success = 2,
    "error" => Error = 3,
    "never" => Never = 4,
} }

names! {
    /// Values are those of `cosmos.gov.v1.VoteOption`.
    Vote, "invalid vote option" {
        "yes" => Yes = 1,
        "abstain" => Abstain = 2,
        "no" => No = 3,
        "no_with_veto" => NoWithVeto = 4,
    }
}

object! {
    Response {
        messages: Vec<SubMsg>,
        /// Empty data replaces a parent's data, and absent data does not.
        data: Option<Bytes>,
        attributes: Vec<Attribute>,
        events: Vec<Event>,
    }
    #[derive(Clone, Debug, Serialize)]
    Event {
        #[serde(rename = "type")]
        kind as "type": String,
        #[serde(serialize_with = "list")]
        attributes: Fresh<Attribute>,
    }
    #[derive(Clone, Debug, Serialize)]
    Attribute = "wvm.EventAttribute" { key: String, value: String, }
    #[derive(Clone, Debug, PartialEq, Eq, Serialize)]
    Coin { denom: String, amount: String, }
    SubMsg { id: u64, msg: CosmosMsg, gas_limit: Option<u64>, reply_on: ReplyOn, }
    CosmosMsg {
        bank: Option<BankMsg>,
        custom: Raw,
        distribution: Option<DistributionMsg>,
        gov: Option<GovMsg>,
        ibc: Option<IBCMsg>,
        staking: Option<StakingMsg>,
        stargate: Option<StargateMsg>,
        wasm: Option<WasmMsg>,
    }
    BankMsg { send: Option<SendMsg>, burn: Option<BurnMsg>, }
    SendMsg { to_address: String, amount: Fresh<Coin>, }
    BurnMsg { amount: Fresh<Coin>, }
    DistributionMsg {
        set_withdraw_address: Option<SetWithdrawAddressMsg>,
        withdraw_delegator_reward: Option<WithdrawDelegatorRewardMsg>,
        fund_community_pool: Option<FundCommunityPoolMsg>,
    }
    SetWithdrawAddressMsg { address: String, }
    WithdrawDelegatorRewardMsg { validator: String, }
    FundCommunityPoolMsg { amount: Fresh<Coin>, }
    GovMsg { vote: Option<VoteMsg>, vote_weighted: Option<VoteWeightedMsg>, }
    VoteMsg { proposal_id: u64, vote: Vote, }
    VoteWeightedMsg { proposal_id: u64, options: Vec<WeightedVote>, }
    WeightedVote = "wvm.WeightedVoteOption" { option: Vote, weight: String, }
    StakingMsg {
        delegate: Option<DelegateMsg>,
        undelegate: Option<UndelegateMsg>,
        redelegate: Option<RedelegateMsg>,
    }
    DelegateMsg { validator: String, amount: Coin, }
    UndelegateMsg { validator: String, amount: Coin, }
    RedelegateMsg { src_validator: String, dst_validator: String, amount: Coin, }
    /// Not supported, but its types are checked as in Go.
    IBCMsg {
        transfer: Option<TransferMsg>,
        send_packet: Option<SendPacketMsg>,
        close_channel: Option<CloseChannelMsg>,
    }
    TransferMsg {
        channel_id: String,
        to_address: String,
        amount: Coin,
        timeout: IBCTimeout,
    }
    SendPacketMsg { channel_id: String, data: Bytes, timeout: IBCTimeout, }
    CloseChannelMsg { channel_id: String, }
    IBCTimeout { block: Option<IBCTimeoutBlock>, timestamp: QuotedU64, }
    IBCTimeoutBlock { revision: u64, height: u64, }
    StargateMsg { type_url: String, value: Bytes, }
    WasmMsg {
        execute: Option<ExecuteMsg>,
        instantiate: Option<InstantiateMsg>,
        instantiate2: Option<Instantiate2Msg>,
        migrate: Option<MigrateMsg>,
        update_admin: Option<UpdateAdminMsg>,
        clear_admin: Option<ClearAdminMsg>,
    }
    ExecuteMsg { contract_addr: String, msg: Bytes, funds: Fresh<Coin>, }
    InstantiateMsg {
        code_id: u64,
        msg: Bytes,
        funds: Fresh<Coin>,
        label: String,
        admin: String,
    }
    Instantiate2Msg {
        code_id: u64,
        msg: Bytes,
        funds: Fresh<Coin>,
        label: String,
        admin: String,
        salt: Bytes,
    }
    MigrateMsg { contract_addr: String, new_code_id: u64, msg: Bytes, }
    UpdateAdminMsg { contract_addr: String, admin: String, }
    ClearAdminMsg { contract_addr: String, }
}

fn list<S: Serializer>(
    attributes: &Fresh<Attribute>,
    s: S,
) -> Result<S::Ok, S::Error> {
    attributes.0.serialize(s)
}

/// Rejects a contract message that JSON parsers could read in different ways:
/// invalid UTF-8, unpaired surrogates, or duplicate keys in one object.
pub fn validate_contract_json(bytes: &[u8]) -> error::Result<()> {
    if !gojson::is_valid(bytes) {
        return Err(wasm::INVALID.error());
    }
    if std::str::from_utf8(bytes).is_err() {
        return Err(wasm::INVALID.wrap("invalid utf-8"));
    }
    // One entry per open container: an object's keys, or None for an array.
    let mut open: Vec<Option<Vec<String>>> = vec![];
    let mut i = 0;
    while i < bytes.len() {
        match bytes[i] {
            b'{' => open.push(Some(vec![])),
            b'[' => open.push(None),
            b'}' | b']' => {
                let mut keys = open.pop().flatten().unwrap_or_default();
                keys.sort_unstable();
                if keys.windows(2).any(|pair| pair[0] == pair[1]) {
                    return Err(wasm::INVALID.wrap("duplicate object key"));
                }
            }
            b'"' => {
                let start = i;
                i += 1;
                while bytes[i] != b'"' {
                    i += if bytes[i] == b'\\' { 2 } else { 1 };
                }
                // serde_json rejects unpaired surrogate escapes.
                let text: String = serde_json::from_slice(&bytes[start..=i])
                    .map_err(|_| {
                        wasm::INVALID.wrap("unpaired utf-16 surrogate")
                    })?;
                let is_key = bytes[i + 1..]
                    .iter()
                    .find(|b| !b.is_ascii_whitespace())
                    .is_some_and(|b| *b == b':');
                if let (true, Some(Some(keys))) = (is_key, open.last_mut()) {
                    keys.push(text);
                }
            }
            _ => {}
        }
        i += 1;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn json_escapes_match_go() {
        assert_eq!(
            to_json(&"<a>&\u{2028}\n\u{1}"),
            br#""\u003ca\u003e\u0026\u2028\n\u0001""#
        );
    }

    #[test]
    fn contract_json_rejects_ambiguous_input() {
        for ok in [
            r#"{"a":{"b":1},"b":[{"a":1},{"a":2}],"c":"x:\"y"}"#,
            r#" "\ud83d\ude00" "#,
            r#"["a","a"]"#,
            "1",
        ] {
            validate_contract_json(ok.as_bytes()).expect(ok);
        }
        for bad in [
            r#"{"a":1,"a":2}"#,
            r#"{"a":1,"\u0061":2}"#,
            r#"{"x":[{"k":1,"k":1}]}"#,
            r#""\ud83d""#,
            r#""\ude00\ud83d""#,
            "{",
            "",
            "{} {}",
        ] {
            assert!(validate_contract_json(bad.as_bytes()).is_err(), "{bad}");
        }
        assert!(validate_contract_json(b"\"\xff\"").is_err());
        let deep = [b"[".repeat(10_001), b"]".repeat(10_001)].concat();
        assert!(validate_contract_json(&deep).is_err());
    }

    #[test]
    fn responses_accept_null_and_unknown_fields() {
        let json =
            br#"{"ok":{"messages":null,"data":"","later":1,"events":[]}}"#;
        let ok = gojson::from_slice::<Outcome<Response>>(json)
            .unwrap()
            .ok
            .unwrap();
        assert!(ok.messages.is_empty());
        assert_eq!(ok.data, Some(Bytes::default()));
        let json = br#"{"messages":[{"id":1,"msg":{"other":{}}}]}"#;
        let sub = gojson::from_slice::<Response>(json)
            .unwrap()
            .messages
            .remove(0);
        assert!(sub.msg.wasm.is_none() && sub.reply_on == ReplyOn::Unset);
    }
}
