//! The `bank` and `auth` modules as the node's router sees them.
//!
//! The `Module` trait's error has no result code yet. Until it does, a caller
//! that reports codes uses the inherent methods, which return this crate's
//! `Error`.

use std::collections::BTreeMap;

use nibiru_node_tx::Int;
use nibiru_node_types::{
    self as types, AnyMsg, BlockCtx, Event, ExecResult, GasMeter, KvRead,
    KvWrite, Module,
};
use nibiru_std::proto::cosmos::auth::v1beta1::{
    QueryAccountRequest, QueryAccountResponse,
};
use nibiru_std::proto::cosmos::bank::v1beta1::{
    Params, QueryAllBalancesResponse, QueryBalanceRequest, QueryBalanceResponse,
    QuerySupplyOfRequest, QuerySupplyOfResponse, QueryTotalSupplyResponse,
};
use nibiru_std::proto::cosmos::base::query::v1beta1::PageResponse;
use nibiru_std::proto::cosmos::base::v1beta1::Coin as ProtoCoin;
use prost::encoding::encode_varint;
use prost::Message;
use ruint::aliases::U256;

pub use wire::PageRequest;

use crate::bank::{event, BALANCES, STORE, SUPPLY};
use crate::coin::parse_amount;
use crate::keys::{has, key};
use crate::{
    coins_to_string, module_address, parse_bech32_address, sdk, validate_denom,
    Accounts, Bank, Coin, Error, GasKv, NativeBank, Result, DENOM_UNIBI,
};

pub const MSG_SEND: &str = "/cosmos.bank.v1beta1.MsgSend";
pub const MSG_MULTI_SEND: &str = "/cosmos.bank.v1beta1.MsgMultiSend";

/// Module accounts that users may not send to: `blockAccAddrs` in
/// `app/app_config.go`. The gov account may receive.
const BLOCKED: [&str; 15] = [
    "fee_collector",
    "distribution",
    "inflation",
    "bonded_tokens_pool",
    "not_bonded_tokens_pool",
    "oracle",
    "transfer",
    "feeibc",
    "interchainaccounts",
    "evm",
    "epochs",
    "sudo",
    "treasury_pool",
    "wasm",
    "tokenfactory",
];

/// Transfers and balance queries over `NativeBank`.
#[derive(Clone, Copy, Debug, Default)]
pub struct BankModule;

impl BankModule {
    /// The checks Go makes on a message before the ante handler. `run` repeats
    /// them, so messages that contracts send are covered too.
    pub fn validate(msg: &AnyMsg) -> Result<()> {
        Transfer::parse(msg).map(drop)
    }

    /// Runs one message for `sender`, who has already been authenticated. After
    /// an error the caller discards the writes.
    pub fn run(
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        sender: &str,
        msg: &AnyMsg,
    ) -> Result<ExecResult> {
        let transfer = Transfer::parse(msg)?;
        let signer = match &transfer {
            Transfer::Send { from, .. } => from,
            Transfer::Multi { input, .. } => &input.address,
        };
        if parse_bech32_address(sender)? != *signer {
            return Err(sdk::unauthorized(format!(
                "{sender} did not sign for the paying account"
            )));
        }
        let before = gas.used();
        let mut kv = GasKv::new(store, gas);
        let events = match transfer {
            Transfer::Send {
                from,
                to,
                to_text,
                coins,
            } => {
                check_send_enabled(&kv, &coins)?;
                check_recipient(&to, &to_text)?;
                NativeBank.send(&mut kv, &from, &to, &coins)?
            }
            Transfer::Multi { input, outputs } => {
                check_send_enabled(&kv, &input.coins)?;
                for output in &outputs {
                    check_recipient(&output.address, &output.text)?;
                }
                multi_send(&mut kv, &input, &outputs)?
            }
        };
        // Both responses are empty messages.
        Ok(ExecResult {
            data: vec![],
            events,
            gas_used: gas.used() - before,
        })
    }

    /// Answers a gRPC query by its full method path.
    pub fn answer(
        store: &dyn KvRead,
        path: &str,
        data: &[u8],
    ) -> Result<Vec<u8>> {
        match path {
            "/cosmos.bank.v1beta1.Query/Balance" => {
                let QueryBalanceRequest { address, denom } =
                    request(data, 2, 0)?;
                validate_denom(&denom).map_err(sdk::invalid_request)?;
                let amount = NativeBank.balance(
                    store,
                    &query_address(&address)?,
                    &denom,
                )?;
                let balance = Some(ProtoCoin {
                    denom,
                    amount: amount.to_string(),
                });
                Ok(QueryBalanceResponse { balance }.encode_to_vec())
            }
            // Nothing can be locked, so every balance is spendable. The two
            // methods have the same request and response fields.
            "/cosmos.bank.v1beta1.Query/AllBalances"
            | "/cosmos.bank.v1beta1.Query/SpendableBalances" => {
                let wire::BalancesRequest {
                    address,
                    pagination,
                } = request(data, 2, 2)?;
                let address = query_address(&address)?;
                let prefix =
                    key(STORE, &[BALANCES, &[address.len() as u8], &address]);
                let (balances, pagination) =
                    coin_page(store, &prefix, pagination)?;
                let response = QueryAllBalancesResponse {
                    balances,
                    pagination: Some(pagination),
                };
                Ok(response.encode_to_vec())
            }
            "/cosmos.bank.v1beta1.Query/TotalSupply" => {
                let wire::SupplyRequest { pagination } = request(data, 1, 1)?;
                let (mut supply, pagination) =
                    coin_page(store, &key(STORE, &[SUPPLY]), pagination)
                        .map_err(|e| match e {
                            Error::Abci { log, .. } => sdk::unknown_request(log),
                            node => node,
                        })?;
                // Go collects a sorted set, also for a reversed page.
                supply.sort_by(|a, b| a.denom.cmp(&b.denom));
                let response = QueryTotalSupplyResponse {
                    supply,
                    pagination: Some(pagination),
                };
                Ok(response.encode_to_vec())
            }
            "/cosmos.bank.v1beta1.Query/SupplyOf" => {
                let QuerySupplyOfRequest { denom } = request(data, 1, 0)?;
                validate_denom(&denom).map_err(sdk::invalid_request)?;
                let amount = NativeBank.supply(store, &denom)?.to_string();
                let amount = Some(ProtoCoin { denom, amount });
                Ok(QuerySupplyOfResponse { amount }.encode_to_vec())
            }
            _ => Err(unknown_query(path)),
        }
    }
}

impl Module for BankModule {
    fn name(&self) -> &str {
        "bank"
    }

    fn execute(
        &self,
        _: &BlockCtx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        sender: &str,
        msg: &AnyMsg,
    ) -> types::Result<ExecResult> {
        Ok(Self::run(store, gas, sender, msg)?)
    }

    fn query(
        &self,
        _: &BlockCtx,
        store: &dyn KvRead,
        path: &str,
        data: &[u8],
    ) -> types::Result<Vec<u8>> {
        Ok(Self::answer(store, path, data)?)
    }
}

/// Account queries. The node changes accounts through ante and the bank, so
/// this module has no messages.
#[derive(Clone, Copy, Debug, Default)]
pub struct AuthModule;

impl AuthModule {
    pub fn answer(
        store: &dyn KvRead,
        path: &str,
        data: &[u8],
    ) -> Result<Vec<u8>> {
        if path != "/cosmos.auth.v1beta1.Query/Account" {
            return Err(unknown_query(path));
        }
        let QueryAccountRequest { address } = request(data, 1, 0)?;
        let account = Accounts::get(store, &query_address(&address)?)?
            .ok_or_else(|| {
                sdk::key_not_found(format!("account {address} not found"))
            })?;
        Ok(QueryAccountResponse {
            account: Some(account.to_any()),
        }
        .encode_to_vec())
    }
}

impl Module for AuthModule {
    fn name(&self) -> &str {
        "auth"
    }

    fn execute(
        &self,
        _: &BlockCtx,
        _: &mut dyn KvWrite,
        _: &mut dyn GasMeter,
        _: &str,
        msg: &AnyMsg,
    ) -> types::Result<ExecResult> {
        Err(types::Error::Unsupported(msg.type_url.clone()))
    }

    fn query(
        &self,
        _: &BlockCtx,
        store: &dyn KvRead,
        path: &str,
        data: &[u8],
    ) -> types::Result<Vec<u8>> {
        Ok(Self::answer(store, path, data)?)
    }
}

/// The messages with text as bytes. Go decodes text that is not UTF-8 and
/// rejects it later with another code, where prost would fail to decode.
mod wire {
    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgSend {
        #[prost(bytes = "vec", tag = "1")]
        pub from_address: Vec<u8>,
        #[prost(bytes = "vec", tag = "2")]
        pub to_address: Vec<u8>,
        #[prost(message, repeated, tag = "3")]
        pub amount: Vec<Coin>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgMultiSend {
        #[prost(message, repeated, tag = "1")]
        pub inputs: Vec<Party>,
        #[prost(message, repeated, tag = "2")]
        pub outputs: Vec<Party>,
    }

    /// An input or an output, which have the same fields.
    #[derive(Clone, PartialEq, prost::Message)]
    pub struct Party {
        #[prost(bytes = "vec", tag = "1")]
        pub address: Vec<u8>,
        #[prost(message, repeated, tag = "2")]
        pub coins: Vec<Coin>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct BalancesRequest {
        #[prost(string, tag = "1")]
        pub address: String,
        #[prost(message, optional, tag = "2")]
        pub pagination: Option<PageRequest>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct SupplyRequest {
        #[prost(message, optional, tag = "1")]
        pub pagination: Option<PageRequest>,
    }

    /// `cosmos.base.query.v1beta1.PageRequest`. The key is optional because Go
    /// tells an empty key from an absent one.
    #[derive(Clone, PartialEq, prost::Message)]
    pub struct PageRequest {
        #[prost(bytes = "vec", optional, tag = "1")]
        pub key: Option<Vec<u8>>,
        #[prost(uint64, tag = "2")]
        pub offset: u64,
        #[prost(uint64, tag = "3")]
        pub limit: u64,
        #[prost(bool, tag = "4")]
        pub count_total: bool,
        #[prost(bool, tag = "5")]
        pub reverse: bool,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct Coin {
        #[prost(bytes = "vec", tag = "1")]
        pub denom: Vec<u8>,
        #[prost(bytes = "vec", tag = "2")]
        pub amount: Vec<u8>,
    }
}

struct Party {
    address: Vec<u8>,
    /// The address as written in the message, which the events repeat.
    text: String,
    coins: Vec<Coin>,
}

/// A bank message that passed Go's `ValidateBasic`.
enum Transfer {
    Send {
        from: Vec<u8>,
        to: Vec<u8>,
        to_text: String,
        coins: Vec<Coin>,
    },
    Multi {
        input: Party,
        outputs: Vec<Party>,
    },
}

impl Transfer {
    fn parse(msg: &AnyMsg) -> Result<Self> {
        let decode_error = |e: prost::DecodeError| sdk::tx_decode(e);
        match msg.type_url.as_str() {
            MSG_SEND => {
                let m = wire::MsgSend::decode(msg.value.as_slice())
                    .map_err(decode_error)?;
                let (from, _) = message_address("from", &m.from_address)?;
                let (to, to_text) = message_address("to", &m.to_address)?;
                Ok(Transfer::Send {
                    from,
                    to,
                    to_text,
                    coins: positive_coins(&m.amount)?,
                })
            }
            MSG_MULTI_SEND => {
                let m = wire::MsgMultiSend::decode(msg.value.as_slice())
                    .map_err(decode_error)?;
                let input = match <[wire::Party; 1]>::try_from(m.inputs) {
                    Ok([input]) => input,
                    Err(none) if none.is_empty() => {
                        return Err(bank_error(
                            2,
                            "no inputs to send transaction",
                        ))
                    }
                    Err(_) => {
                        return Err(bank_error(
                            9,
                            "multiple senders not allowed",
                        ))
                    }
                };
                if m.outputs.is_empty() {
                    return Err(bank_error(3, "no outputs to send transaction"));
                }
                let party = |kind: &str, party: &wire::Party| -> Result<Party> {
                    let (address, text) = message_address(kind, &party.address)?;
                    Ok(Party {
                        address,
                        text,
                        coins: positive_coins(&party.coins)?,
                    })
                };
                let input = party("input", &input)?;
                let mut outputs = Vec::with_capacity(m.outputs.len());
                let mut total: BTreeMap<String, U256> = BTreeMap::new();
                for output in &m.outputs {
                    let output = party("output", output)?;
                    // Go adds each output before it checks the next one, so
                    // the first problem decides the error.
                    for coin in &output.coins {
                        let sum = total.entry(coin.denom.clone()).or_default();
                        *sum = sum
                            .checked_add(coin.amount)
                            .ok_or_else(|| sdk::panicked("integer overflow"))?;
                    }
                    outputs.push(output);
                }
                check_totals(&input, total)?;
                Ok(Transfer::Multi { input, outputs })
            }
            url => {
                Err(sdk::unknown_request(format!("can't route message {url}")))
            }
        }
    }
}

fn check_totals(input: &Party, total: BTreeMap<String, U256>) -> Result<()> {
    if total.len() != input.coins.len() {
        return Err(bank_error(4, "sum inputs != sum outputs"));
    }
    for ((denom, amount), coin) in total.into_iter().zip(&input.coins) {
        if denom != coin.denom {
            // `Coin.IsEqual` panics instead of answering no.
            return Err(sdk::panicked(format!(
                "invalid coin denominations; {}, {denom}",
                coin.denom
            )));
        }
        if amount != coin.amount {
            return Err(bank_error(4, "sum inputs != sum outputs"));
        }
    }
    Ok(())
}

/// `InputOutputCoins` for the single input that messages may have.
fn multi_send(
    store: &mut dyn KvWrite,
    input: &Party,
    outputs: &[Party],
) -> Result<Vec<Event>> {
    let holds_nibi =
        |party: &&Party| party.coins.iter().any(|c| c.denom == DENOM_UNIBI);
    let mut events = vec![
        NativeBank.sub_coins(store, &input.address, &input.coins)?,
        event("message", &[("sender", &input.text)]),
    ];
    for output in outputs {
        events.push(NativeBank.add_coins(
            store,
            &output.address,
            &output.coins,
        )?);
        let amount = coins_to_string(&output.coins);
        events.push(event(
            "transfer",
            &[("recipient", &output.text), ("amount", &amount)],
        ));
        if !Accounts::has(store, &output.address)? {
            Accounts::create(store, &output.address)?;
        }
    }
    let changed: Vec<&str> = std::iter::once(input)
        .chain(outputs)
        .filter(holds_nibi)
        .map(|party| party.text.as_str())
        .collect();
    if !changed.is_empty() {
        let addresses = changed.join(", ");
        events.push(event(
            "wei_change",
            &[
                ("wei_change_reason", "bank.InputOutputCoins"),
                ("wei_change_addrs", &addresses),
            ],
        ));
    }
    Ok(events)
}

/// `IsSendEnabledCoins`, with the reads Go pays for.
pub fn check_send_enabled(store: &dyn KvRead, coins: &[Coin]) -> Result<()> {
    let params = store.get(&key(STORE, &[&[0x05]]))?.unwrap_or_default();
    let default = Params::decode(params.as_slice())
        .map_err(Error::corrupt)?
        .default_send_enabled;
    for coin in coins {
        let entry = key(STORE, &[&[0x04], coin.denom.as_bytes()]);
        // Go asks whether the entry exists and then reads it, and pays for both.
        let enabled = if has(store, &entry)? {
            // A protobuf `BoolValue`: field 1 is present only when true.
            store
                .get(&entry)?
                .is_some_and(|value| value == [0x08, 0x01])
        } else {
            default
        };
        if !enabled {
            let log = format!("{} transfers are currently disabled", coin.denom);
            return Err(bank_error(
                5,
                &format!("{log}: send transactions are disabled"),
            ));
        }
    }
    Ok(())
}

/// Refuses module accounts that may not be paid. `text` is the address as the
/// error should show it.
pub fn check_recipient(address: &[u8], text: &str) -> Result<()> {
    if BLOCKED.iter().any(|name| module_address(name) == address) {
        return Err(sdk::unauthorized(format!(
            "{text} is not allowed to receive funds"
        )));
    }
    Ok(())
}

/// The address and its text. Text that is not UTF-8 cannot be bech32.
fn message_address(kind: &str, text: &[u8]) -> Result<(Vec<u8>, String)> {
    let text = String::from_utf8_lossy(text).into_owned();
    let address = parse_bech32_address(&text).map_err(|e| {
        sdk::invalid_address(format!("invalid {kind} address: {e}"))
    })?;
    Ok((address, text))
}

fn positive_coins(coins: &[wire::Coin]) -> Result<Vec<Coin>> {
    let text = |b: &[u8]| String::from_utf8_lossy(b).into_owned();
    let invalid = || {
        let all: Vec<_> = coins
            .iter()
            .map(|c| text(&c.amount) + &text(&c.denom))
            .collect();
        sdk::invalid_coins(all.join(","))
    };
    let mut out: Vec<Coin> = Vec::with_capacity(coins.len());
    for coin in coins {
        let denom = text(&coin.denom);
        if validate_denom(&denom).is_err()
            || out.last().is_some_and(|last| denom <= last.denom)
        {
            return Err(invalid());
        }
        if coin.amount.is_empty() {
            return Err(sdk::panicked("nil pointer dereference"));
        }
        let amount = Int::parse(&coin.amount)
            .ok_or_else(|| sdk::tx_decode("invalid integer"))?;
        if amount.negative || amount.abs.is_zero() {
            return Err(invalid());
        }
        out.push(Coin::new(denom, amount.abs));
    }
    if out.is_empty() {
        return Err(invalid());
    }
    Ok(out)
}

fn bank_error(code: u32, log: &str) -> Error {
    Error::Abci {
        codespace: "bank",
        code,
        log: log.into(),
    }
}

fn unknown_query(path: &str) -> Error {
    sdk::unknown_request(format!("unknown query path: {path}"))
}

/// Decodes a request that has the fields 1 to `fields`. Field `page` is a
/// `PageRequest`, or none is if it is 0.
fn request<M: Message + Default>(
    data: &[u8],
    fields: i32,
    page: i32,
) -> Result<M> {
    let data = known_fields(data, fields, page)
        .ok_or_else(|| sdk::invalid_request("malformed request"))?;
    M::decode(data.as_slice()).map_err(sdk::invalid_request)
}

/// Writes the known fields again in the form that prost reads. Go's generated
/// code accepts more: it drops the bits of a number over 64 bits, and skips
/// unknown groups whose ends have another number.
/// shortcut: queries only, replace it with the shared reader in crate tx when
/// that exists. bft-proto/src/decode.rs has the same rules for consensus.
fn known_fields(mut data: &[u8], fields: i32, page: i32) -> Option<Vec<u8>> {
    let mut out = vec![];
    let mut depth = 0;
    while !data.is_empty() {
        let tag = go_varint(&mut data)?;
        let (field, wire_type) = ((tag >> 3) as i32, tag & 7);
        if depth == 0 && field <= 0 {
            return None;
        }
        let known = depth == 0 && field <= fields;
        let mut value = vec![];
        match wire_type {
            0 => encode_varint(go_varint(&mut data)?, &mut value),
            2 => {
                let len = usize::try_from(go_varint(&mut data)?).ok()?;
                let mut bytes = data.split_off(..len)?.to_vec();
                if known && field == page {
                    bytes = known_fields(&bytes, 5, 0)?;
                }
                encode_varint(bytes.len() as u64, &mut value);
                value.extend(bytes);
            }
            1 | 5 => {
                let len = if wire_type == 1 { 8 } else { 4 };
                value = data.split_off(..len)?.to_vec();
            }
            3 if !known => depth += 1,
            4 if depth > 0 => depth -= 1,
            _ => return None,
        }
        if known {
            encode_varint((field as u64) << 3 | wire_type, &mut out);
            out.extend(value);
        }
    }
    (depth == 0).then_some(out)
}

fn go_varint(data: &mut &[u8]) -> Option<u64> {
    let mut number = 0;
    for shift in (0..64).step_by(7) {
        let byte = *data.split_off_first()?;
        number |= u64::from(byte & 0x7F) << shift;
        if byte < 0x80 {
            return Some(number);
        }
    }
    None
}

fn query_address(text: &str) -> Result<Vec<u8>> {
    parse_bech32_address(text)
        .map_err(|e| sdk::invalid_request(format!("invalid address: {e}")))
}

/// Reads one page of `denom -> amount` records under `prefix`.
fn coin_page(
    store: &dyn KvRead,
    prefix: &[u8],
    page: Option<PageRequest>,
) -> Result<(Vec<ProtoCoin>, PageResponse)> {
    let (records, response) = paginate(store, prefix, page.unwrap_or_default())?;
    let coins = records
        .into_iter()
        .map(|(denom, amount)| {
            let denom = String::from_utf8(denom).map_err(Error::corrupt)?;
            Ok(ProtoCoin {
                denom,
                amount: parse_amount(&amount)?.to_string(),
            })
        })
        .collect::<Result<_>>()?;
    Ok((coins, response))
}

/// One page of the records whose state key starts with `prefix`, exactly as
/// Go's `query.Paginate` answers.
///
/// `prefix` is a whole state key prefix, store name included, as `store_key`
/// builds it. The returned keys and `next_key` are the part after it.
///
/// - Records come in key order, or backwards with `reverse`.
/// - A page starts at `key`, which is a `next_key` of an earlier answer, or
///   after `offset` records. Both together are an error, even an empty key.
/// - `limit` 0 means 100 records and the total. Any other limit is used as it
///   is: the caller sets a maximum if it wants one.
/// - `next_key` is empty on the last page.
/// - The total is counted only for a page without a key, and counting reads
///   every record under `prefix`.
/// - Odd requests follow Go too: `offset + limit` wraps around, and a reverse
///   page from the last key is an error.
///
/// It only reads, and returns the records undecoded.
pub fn paginate(
    store: &dyn KvRead,
    prefix: &[u8],
    page: PageRequest,
) -> Result<(Vec<types::Record>, PageResponse)> {
    if page.offset > 0 && page.key.is_some() {
        return Err(sdk::invalid_request(
            "paginate: invalid request, either offset or key is expected, got both",
        ));
    }
    let (limit, count_total) = match page.limit {
        0 => (100, true),
        limit => (limit, page.count_total),
    };
    let key = page.key.unwrap_or_default();
    // Keys carry the total only for offsets.
    let count_total = count_total && key.is_empty();
    let at_key = [prefix, &key].concat();
    let after_all = prefix_end(prefix);
    let (start, end) = if page.reverse && !key.is_empty() {
        // Go starts at the first record from the key on, and ends the range at
        // the one after it. It panics when there is no such record, and reads
        // everything when no record follows the key.
        let mut rows = store.range(Some(&at_key), Some(&after_all), false)?;
        let end = match (rows.next().transpose()?, rows.next().transpose()?) {
            (None, _) => after_all,
            (Some(_), Some((next, _))) => next,
            (Some(_), None) => {
                return Err(sdk::unknown_request(
                    "prefixIterator invalid, cannot call Key()",
                ))
            }
        };
        (prefix.to_vec(), end)
    } else {
        (at_key, after_all)
    };
    // Go's sums wrap around.
    let last = page.offset.wrapping_add(limit);
    let (mut count, mut records, mut next_key) = (0u64, vec![], vec![]);
    for record in store.range(Some(&start), Some(&end), page.reverse)? {
        let (key, value) = record?;
        count += 1;
        if count <= page.offset {
            continue;
        }
        let key = key[prefix.len()..].to_vec();
        if count <= last {
            records.push((key, value));
        } else if count == last.wrapping_add(1) {
            next_key = key;
            if !count_total {
                break;
            }
        }
    }
    let total = if count_total { count } else { 0 };
    Ok((
        records,
        PageResponse {
            next_key: next_key.into(),
            total,
        },
    ))
}

/// The first key after every key that starts with `prefix`. State keys start
/// with a store name, so some byte is always below 0xFF.
fn prefix_end(prefix: &[u8]) -> Vec<u8> {
    let mut end = prefix.to_vec();
    while end.last() == Some(&0xFF) {
        end.pop();
    }
    if let Some(last) = end.last_mut() {
        *last += 1;
    }
    end
}

#[cfg(test)]
#[path = "module_test.rs"]
mod module_test;
