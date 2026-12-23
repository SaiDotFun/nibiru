//! `query`: the flags of all queries, and the queries that have no module.

use std::collections::BTreeMap;
use std::path::Path;
use std::time::Duration;

use anyhow::{anyhow, bail, ensure, Context as _, Result};
use base64::prelude::{Engine, BASE64_STANDARD};
use clap::{Args, Subcommand};
use nibiru_node_tx::{EthTx, EthTxKind};
use prost_reflect::{DynamicMessage, ReflectMessage, Value as ProtoValue};
use serde_json::value::RawValue;
use serde_json::{json, Value};

use crate::context::{check_format, print_json, print_proto, to_json, Client, TX_RESPONSE};
use crate::io::Io;
use crate::output::{go_json, indent, object};
use crate::proto_json::descriptor;
use crate::pubkey::parse_address;
use crate::{bank, config, evm, wasm};

const PENDING_EVENT: &str = "pending_ethereum_tx";

#[derive(Subcommand)]
pub enum QueryCommand {
    /// Querying commands for the bank module
    #[command(subcommand)]
    Bank(bank::BankQuery),
    /// Querying commands for the wasm module
    #[command(subcommand)]
    Wasm(wasm::WasmQuery),
    /// Query commands for the x/evm module
    #[command(subcommand)]
    Evm(evm::EvmQuery),
    /// Query for account by address
    Account {
        address: String,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Get verified data for the block at given height
    Block {
        height: Option<u64>,
        /// Node to connect to
        #[arg(long, short)]
        node: Option<String>,
    },
    /// Get the full tendermint validator set at given height
    TendermintValidatorSet {
        #[arg(id = "at_height", value_name = "HEIGHT")]
        height: Option<i64>,
        /// Query a specific page of paginated results
        #[arg(long, default_value_t = 1)]
        page: u32,
        /// Query number of results returned per page
        #[arg(long, default_value_t = 100)]
        limit: u32,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Query a transaction by CometBFT hash or EVM transaction hash
    Tx {
        hash: String,
        /// The type to use when querying tx: hash, acc_seq, or signature
        #[arg(long, default_value = "hash")]
        r#type: String,
        /// Print the native eth_getTransactionByHash JSON response; requires a 0x-prefixed EVM hash
        #[arg(long)]
        evm: bool,
        /// Include the complete Comet transaction response and native EVM transaction when available
        #[arg(long)]
        details: bool,
        /// EVM JSON-RPC endpoint for --evm and pending EVM transaction lookup
        #[arg(long, default_value = "")]
        evm_rpc: String,
        #[command(flatten)]
        query: QueryFlags,
    },
}

#[derive(Args)]
pub struct QueryFlags {
    /// <host>:<port> to Tendermint RPC interface for this chain
    #[arg(long)]
    node: Option<String>,
    /// Use a specific height to query state at (this can error if the node is pruning state)
    #[arg(long, default_value_t = 0)]
    height: i64,
    /// Output format (text|json)
    #[arg(long, short)]
    output: Option<String>,
    /// The network chain ID
    #[arg(long)]
    chain_id: Option<String>,
}

impl QueryFlags {
    pub fn format(&self, home: &Path) -> Result<String> {
        let format = match &self.output {
            Some(format) => format.clone(),
            None => config::load(home)?.output,
        };
        check_format(&format)?;
        Ok(format)
    }

    /// The client, and the height to query at.
    pub fn connect(&self, home: &Path) -> Result<(Client, i64)> {
        Ok((connect(self.node.clone(), home)?, self.height))
    }

    pub fn print(&self, path: &str, request: &str, home: &Path, io: &mut Io) -> Result<()> {
        let format = self.format(home)?;
        let (client, height) = self.connect(home)?;
        let (name, response) = client.query_json(path, request, height)?;
        print_proto(&name, &response, &format, io)
    }

    /// Prints one message of the response.
    pub fn print_field(
        &self,
        path: &str,
        request: &str,
        field: &str,
        home: &Path,
        io: &mut Io,
    ) -> Result<()> {
        let format = self.format(home)?;
        match self.field(path, request, field, home)? {
            ProtoValue::Message(message) => {
                let bytes = prost::Message::encode_to_vec(&message);
                print_proto(message.descriptor().full_name(), &bytes, &format, io)
            }
            _ => bail!("{field} is not a message"),
        }
    }

    /// The bytes in one field of the response.
    pub fn bytes(&self, path: &str, request: &str, field: &str, home: &Path) -> Result<Vec<u8>> {
        match self.field(path, request, field, home)? {
            ProtoValue::Bytes(bytes) => Ok(bytes.into()),
            _ => bail!("{field} has no bytes"),
        }
    }

    fn field(&self, path: &str, request: &str, field: &str, home: &Path) -> Result<ProtoValue> {
        let (client, height) = self.connect(home)?;
        let (name, response) = client.query_json(path, request, height)?;
        let message = DynamicMessage::decode(descriptor(&name)?, response)?;
        let value = message.get_field_by_name(field);
        Ok(value.with_context(|| format!("the response has no {field}"))?.into_owned())
    }
}

fn connect(node: Option<String>, home: &Path) -> Result<Client> {
    match node {
        Some(node) => Client::connect(&node),
        None => Client::connect(&config::load(home)?.node),
    }
}

#[derive(Args)]
pub struct WasmPageFlags {
    /// Pagination page-key, in base64
    #[arg(long, default_value = "")]
    page_key: String,
    /// Pagination limit
    #[arg(long, default_value_t = 100)]
    limit: u64,
    /// Results are sorted in descending order
    #[arg(long)]
    reverse: bool,
}

impl WasmPageFlags {
    pub fn json(&self) -> Result<String> {
        page_json(BASE64_STANDARD.decode(&self.page_key)?, 0, self.limit, false, self.reverse)
    }
}

#[derive(Args)]
pub struct PageFlags {
    /// Pagination page to query for. This sets offset to a multiple of limit
    #[arg(long, default_value_t = 1)]
    page: u64,
    /// Pagination page-key
    #[arg(long, default_value = "")]
    page_key: String,
    /// Pagination offset
    #[arg(long, default_value_t = 0)]
    offset: u64,
    /// Pagination limit
    #[arg(long, default_value_t = 100)]
    limit: u64,
    /// Count total number of records
    #[arg(long)]
    count_total: bool,
    /// Results are sorted in descending order
    #[arg(long)]
    reverse: bool,
}

impl PageFlags {
    /// Go takes the key as it is, except in a few commands that decode base64.
    pub fn json(&self, base64: bool) -> Result<String> {
        ensure!(
            self.page <= 1 || self.offset == 0,
            "page and offset cannot be used together: invalid request"
        );
        let offset = match self.page {
            0 | 1 => self.offset,
            page => (page - 1).checked_mul(self.limit).context("the page is too high")?,
        };
        let key = match base64 {
            true => BASE64_STANDARD.decode(&self.page_key)?,
            false => self.page_key.clone().into(),
        };
        page_json(key, offset, self.limit, self.count_total, self.reverse)
    }
}

fn page_json(
    key: Vec<u8>,
    offset: u64,
    limit: u64,
    count_total: bool,
    reverse: bool,
) -> Result<String> {
    let request = json!({
        "key": BASE64_STANDARD.encode(key),
        "offset": offset.to_string(),
        "limit": limit.to_string(),
        "count_total": count_total,
        "reverse": reverse,
    });
    Ok(request.to_string())
}

type Fields = BTreeMap<String, Box<RawValue>>;

fn take(fields: &mut Fields, key: &str) -> Result<String> {
    let value = fields.remove(key).with_context(|| format!("the node's answer has no {key}"))?;
    Ok(value.get().into())
}

/// The status, with the names that Go gives the parts here.
pub fn status(node: Option<String>, home: &Path, io: &mut Io) -> Result<()> {
    let status = connect(node, home)?.rpc("status", json!({}))?;
    let mut status: Fields = serde_json::from_str(status.get())?;
    let mut validator: Fields = serde_json::from_str(&take(&mut status, "validator_info")?)?;
    let validator = object(&[
        ("Address", take(&mut validator, "address")?),
        ("PubKey", take(&mut validator, "pub_key")?),
        ("VotingPower", take(&mut validator, "voting_power")?),
    ]);
    let status = object(&[
        ("NodeInfo", take(&mut status, "node_info")?),
        ("SyncInfo", take(&mut status, "sync_info")?),
        ("ValidatorInfo", validator),
    ]);
    Ok(writeln!(io.out, "{status}")?)
}

pub fn run(command: QueryCommand, home: &Path, io: &mut Io) -> Result<()> {
    match command {
        QueryCommand::Bank(command) => bank::run_query(command, home, io),
        QueryCommand::Wasm(command) => wasm::run_query(command, home, io),
        QueryCommand::Evm(command) => evm::run_query(command, home, io),
        QueryCommand::Account { address, query } => {
            let format = query.format(home)?;
            let address = parse_address(&address)?;
            let (client, height) = query.connect(home)?;
            let account = client.account_json(&address, height).or_else(|error| {
                let status: Value = serde_json::from_str(client.rpc("status", json!({}))?.get())?;
                ensure!(
                    status["sync_info"]["catching_up"] == true,
                    "your node may be syncing, please check node status using `/status`: {error}"
                );
                Err(error)
            })?;
            print_json(&account, &format, io)
        }
        QueryCommand::Block { height, node } => {
            let params = match height {
                Some(height) => json!({ "height": height.to_string() }),
                None => json!({}),
            };
            let block = connect(node, home)?.rpc("block", params)?;
            // Go's client writes empty lists as null.
            Ok(writeln!(io.out, "{}", block.get().replace(":[]", ":null"))?)
        }
        QueryCommand::TendermintValidatorSet { height, page, limit, query } => {
            let format = query.format(home)?;
            let mut params = json!({ "page": page.to_string(), "per_page": limit.to_string() });
            if let Some(height) = height.filter(|h| *h > 0) {
                params["height"] = height.to_string().into();
            }
            let set = query.connect(home)?.0.rpc("validators", params)?;
            print_json(&validators_json(set.get())?, &format, io)
        }
        QueryCommand::Tx { hash, r#type, evm, details, evm_rpc, query } => match &*r#type {
            "hash" => {
                ensure!(!(evm && details), "--evm and --details cannot be used together");
                let chain_id = match &query.chain_id {
                    Some(id) => id.clone(),
                    None => config::load(home)?.chain_id,
                };
                let json = if evm {
                    ensure!(
                        is_evm_hash(&hash),
                        "--evm requires a 0x-prefixed EVM transaction hash"
                    );
                    let hash = hash_bytes(&hash)?;
                    pending_tx(&evm_endpoint(&evm_rpc, &chain_id)?, &hash)?.get().into()
                } else {
                    let client = query.connect(home)?.0;
                    find_tx(&client, &hash, details, &evm_rpc, &chain_id)?
                };
                Ok(writeln!(io.out, "{}", indent(&json))?)
            }
            kind => {
                ensure!(!evm && !details, "--evm and --details require --type=hash");
                let (key, given) = match kind {
                    "acc_seq" => ("acc_seq", "address and sequence combination"),
                    "signature" => ("signature", "signatures"),
                    _ => bail!("unknown --type value {kind}"),
                };
                let events: Vec<_> =
                    hash.split(',').map(|value| format!("tx.{key}='{value}'")).collect();
                let format = query.format(home)?;
                let client = query.connect(home)?.0;
                let found = search(&client, &events.join(" AND "))?;
                match &found[..] {
                    [] => bail!("found no txs matching given {given}"),
                    [tx] => {
                        let hash = tx["hash"].as_str().context("a transaction has no hash")?;
                        print_proto(TX_RESPONSE, &client.tx(hash)?, &format, io)
                    }
                    many => bail!("found {} txs matching given {given}", many.len()),
                }
            }
        },
    }
}

fn validators_json(set: &str) -> Result<String> {
    let set: Value = serde_json::from_str(set)?;
    let validators = set["validators"].as_array().context("the node's answer has no validators")?;
    let validators = validators
        .iter()
        .map(|v| {
            let address = hex::decode(v["address"].as_str().unwrap_or_default())?;
            let key = object(&[
                ("type", go_json(&v["pub_key"]["type"])),
                ("value", go_json(&v["pub_key"]["value"])),
            ]);
            Ok(object(&[
                ("address", go_json(&crate::pubkey::bech32("nibivalcons", &address)?)),
                ("pub_key", key),
                ("proposer_priority", go_json(&v["proposer_priority"])),
                ("voting_power", go_json(&v["voting_power"])),
            ]))
        })
        .collect::<Result<Vec<_>>>()?;
    Ok(object(&[
        ("block_height", go_json(&set["block_height"])),
        ("validators", format!("[{}]", validators.join(","))),
        ("total", go_json(&set["total"])),
    ]))
}

/// Up to two transactions with this event.
fn search(client: &Client, query: &str) -> Result<Vec<Value>> {
    let params = json!({ "query": query, "prove": true, "page": "1", "per_page": "2" });
    let mut found: Value = serde_json::from_str(client.rpc("tx_search", params)?.get())?;
    match found["txs"].take() {
        Value::Array(txs) => Ok(txs),
        _ => Ok(vec![]),
    }
}

fn is_evm_hash(text: &str) -> bool {
    text.starts_with("0x") || text.starts_with("0X")
}

fn hash_bytes(text: &str) -> Result<[u8; 32]> {
    let invalid = |why: &str| {
        anyhow!(
            "invalid transaction hash: {why}; expected a bare 64-character hexadecimal CometBFT hash \
             or a 0x-prefixed 64-character hexadecimal EVM hash"
        )
    };
    let digits = if is_evm_hash(text) { &text[2..] } else { text };
    ensure!(digits.len() == 64, invalid("input must contain exactly 32 bytes"));
    let mut hash = [0; 32];
    hex::decode_to_slice(digits, &mut hash)
        .map_err(|_| invalid("input contains non-hexadecimal characters"))?;
    Ok(hash)
}

/// The JSON of a transaction in Go's summary form.
fn find_tx(
    client: &Client,
    text: &str,
    details: bool,
    evm_rpc: &str,
    chain_id: &str,
) -> Result<String> {
    let hash = hash_bytes(text)?;
    let found: Value = if is_evm_hash(text) {
        let mut found =
            search(client, &format!("{PENDING_EVENT}.eth_hash='0x{}'", hex::encode(hash)))?;
        match found.len() {
            0 => {
                let tx = pending_tx(&evm_endpoint(evm_rpc, chain_id)?, &hash)?;
                return pending_summary(tx.get(), details);
            }
            1 => found.remove(0),
            n => bail!(
                "expected one committed transaction for EVM hash 0x{}, found {n}",
                hex::encode(hash)
            ),
        }
    } else {
        let params = json!({ "hash": BASE64_STANDARD.encode(hash), "prove": true });
        serde_json::from_str(client.rpc("tx", params)?.get())?
    };
    let comet_hash = found["hash"].as_str().context("a transaction has no hash")?;
    let bytes = BASE64_STANDARD.decode(found["tx"].as_str().context("a transaction has no bytes")?)?;
    let tx = nibiru_node_tx::decode(&bytes).map_err(|e| anyhow!("{e}"))?;
    // shortcut: an Ethereum message is found only when it is the only message,
    // which is what the chain accepts.
    let eth_tx = tx.eth_msg().and_then(|m| m.tx()).ok();
    let eth_hash = eth_tx.as_ref().map(|t| hex_json(&t.hash)).unwrap_or(go_json(""));
    let messages: Vec<_> = tx.messages.iter().map(|m| &m.type_url).collect();

    let response = to_json(TX_RESPONSE, &client.tx(comet_hash)?)?;
    let mut part: Fields = serde_json::from_str(&response)?;
    let mut out = vec![("txhash", take(&mut part, "txhash")?), ("eth_hash", eth_hash)];
    for key in ["height", "timestamp", "code", "codespace", "data", "info", "gas_wanted", "gas_used"]
    {
        let value = take(&mut part, key)?;
        if value != "\"\"" || matches!(key, "data" | "info") {
            out.push((key, value));
        }
    }
    if !messages.is_empty() {
        out.push(("messages", go_json(&messages)));
    }
    for key in ["raw_log", "logs", "events", "tx"] {
        out.push((key, take(&mut part, key)?));
    }
    let evm = match eth_tx.filter(|_| is_evm_hash(text)) {
        Some(tx) => Some(committed_evm_tx(client, &found, &tx, chain_id)?),
        None => None,
    };
    if let Some(tx) = &evm {
        out.push(("evm", evm_summary(tx)));
    }
    if details {
        out.push(("comet", response));
        if let Some(tx) = &evm {
            out.push(("evm_rpc", evm_rpc_json(tx)));
        }
    }
    Ok(object(&out))
}

/// Field names in the Ethereum RPC, in Go's order, and whether Go leaves out a
/// missing value.
const EVM_RPC: [(&str, bool); 19] = [
    ("blockHash", false),
    ("blockNumber", false),
    ("from", false),
    ("gas", false),
    ("gasPrice", false),
    ("maxFeePerGas", true),
    ("maxPriorityFeePerGas", true),
    ("hash", false),
    ("input", false),
    ("nonce", false),
    ("to", false),
    ("transactionIndex", false),
    ("value", false),
    ("type", false),
    ("accessList", true),
    ("chainId", true),
    ("v", false),
    ("r", false),
    ("s", false),
];

/// The same for the summary, with the name there.
const EVM_SUMMARY: [(&str, &str, bool); 14] = [
    ("hash", "hash", false),
    ("blockHash", "block_hash", true),
    ("blockNumber", "block_number", true),
    ("from", "from", false),
    ("gas", "gas", false),
    ("gasPrice", "gas_price", false),
    ("maxFeePerGas", "max_fee_per_gas", true),
    ("maxPriorityFeePerGas", "max_priority_fee_per_gas", true),
    ("input", "input", false),
    ("nonce", "nonce", false),
    ("to", "to", false),
    ("transactionIndex", "transaction_index", true),
    ("value", "value", false),
    ("type", "type", false),
];

fn evm_field(tx: &Value, key: &str, optional: bool) -> Option<String> {
    (!optional || !tx[key].is_null()).then(|| go_json(&tx[key]))
}

fn evm_rpc_json(tx: &Value) -> String {
    let fields: Vec<_> =
        EVM_RPC.iter().filter_map(|(key, opt)| Some((*key, evm_field(tx, key, *opt)?))).collect();
    object(&fields)
}

fn evm_summary(tx: &Value) -> String {
    let fields: Vec<_> = EVM_SUMMARY
        .iter()
        .filter_map(|(key, name, opt)| Some((*name, evm_field(tx, key, *opt)?)))
        .collect();
    object(&fields)
}

fn hex_json(bytes: &[u8]) -> String {
    go_json(&format!("0x{}", hex::encode(bytes)))
}

/// A committed transaction in the form of `eth_getTransactionByHash`.
fn committed_evm_tx(client: &Client, found: &Value, tx: &EthTx, chain_id: &str) -> Result<Value> {
    let height = found["height"].as_str().context("a transaction has no height")?;
    let block: Value =
        serde_json::from_str(client.rpc("block", json!({ "height": height }))?.get())?;
    let block_hash = block["block_id"]["hash"].as_str().context("a block has no hash")?;
    let events = found["tx_result"]["events"].as_array();
    let index: u32 = events
        .into_iter()
        .flatten()
        .filter(|e| e["type"] == PENDING_EVENT)
        .flat_map(|e| e["attributes"].as_array().into_iter().flatten())
        .find(|a| a["key"] == "index")
        .and_then(|a| a["value"].as_str()?.parse().ok())
        .context("committed transaction does not expose an EVM index")?;

    let hex = |bytes: &[u8]| format!("0x{}", hex::encode(bytes));
    // Numbers have no leading zeros.
    let number = |bytes: &[u8]| {
        let digits = hex::encode(bytes);
        let digits = digits.trim_start_matches('0');
        format!("0x{}", if digits.is_empty() { "0" } else { digits })
    };
    let is_legacy = tx.kind == EthTxKind::Legacy;
    let is_dynamic = tx.kind == EthTxKind::DynamicFee;
    let chain = match is_legacy {
        true => format!("{:#x}", nibiru_node_ante::eth_chain_id(chain_id)),
        false => format!("{:#x}", tx.chain_id),
    };
    let accesses: Vec<_> = tx
        .access_list
        .iter()
        .map(|(address, keys)| {
            let keys: Vec<_> = keys.iter().map(|k| hex(k)).collect();
            json!({ "address": hex(address), "storageKeys": keys })
        })
        .collect();
    let from = tx.sender(tx.chain_id).unwrap_or_default();
    Ok(json!({
        "blockHash": format!("0x{}", block_hash.to_lowercase()),
        "blockNumber": format!("{:#x}", height.parse::<u64>()?),
        "from": hex(&from),
        "gas": format!("{:#x}", tx.gas_limit),
        // Wallets see a base fee of zero, and Go shows it as the price.
        "gasPrice": "0x0",
        "maxFeePerGas": is_dynamic.then(|| format!("{:#x}", tx.gas_fee_cap)),
        "maxPriorityFeePerGas": is_dynamic.then(|| format!("{:#x}", tx.gas_tip_cap)),
        "hash": hex(&tx.hash),
        "input": hex(&tx.data),
        "nonce": format!("{:#x}", tx.nonce),
        "to": tx.to.map(|to| hex(&to)),
        "transactionIndex": format!("{index:#x}"),
        "value": format!("{:#x}", tx.value),
        "type": match tx.kind {
            EthTxKind::Legacy => "0x0",
            EthTxKind::AccessList => "0x1",
            EthTxKind::DynamicFee => "0x2",
        },
        "accessList": (!is_legacy).then_some(accesses),
        "chainId": chain,
        "v": number(&tx.v),
        "r": number(&tx.r),
        "s": number(&tx.s),
    }))
}

fn pending_summary(tx: &str, details: bool) -> Result<String> {
    let tx: Value =
        serde_json::from_str(tx).context("invalid eth_getTransactionByHash response")?;
    let empty = go_json("");
    let mut out = vec![
        ("txhash", empty.clone()),
        ("eth_hash", go_json(&tx["hash"])),
        ("data", empty.clone()),
        ("info", empty.clone()),
        ("raw_log", empty),
        ("logs", "[]".into()),
        ("events", "[]".into()),
        ("evm", evm_summary(&tx)),
    ];
    if tx["blockHash"].is_null() {
        out.push(("pending", "true".into()));
    }
    if details {
        out.push(("evm_rpc", evm_rpc_json(&tx)));
    }
    Ok(object(&out))
}

fn evm_endpoint(flag: &str, chain_id: &str) -> Result<String> {
    Ok(match (flag, chain_id) {
        ("", "cataclysm-1") => "https://evm-rpc.nibiru.fi".into(),
        ("", "nibiru-testnet-2") => "https://evm-rpc.testnet-2.nibiru.fi".into(),
        ("", _) => bail!(
            "no EVM JSON-RPC endpoint is configured for chain {chain_id:?}; provide --evm-rpc"
        ),
        (url, _) => url.into(),
    })
}

/// Asks an Ethereum RPC server for a transaction.
fn pending_tx(endpoint: &str, hash: &[u8; 32]) -> Result<Box<RawValue>> {
    let hash = format!("0x{}", hex::encode(hash));
    let request = json!({
        "jsonrpc": "2.0",
        "id": 1,
        "method": "eth_getTransactionByHash",
        "params": [hash],
    });
    let agent: ureq::Agent = ureq::Agent::config_builder()
        .timeout_global(Some(Duration::from_secs(10)))
        .build()
        .into();
    let answer = agent
        .post(endpoint)
        .header("Content-Type", "application/json")
        .send(request.to_string())
        .and_then(|mut response| response.body_mut().read_to_string())
        .context("EVM JSON-RPC request failed")?;
    let mut answer: Fields = serde_json::from_str(&answer)?;
    if let Some(error) = answer.remove("error").filter(|e| e.get() != "null") {
        let error: Value = serde_json::from_str(error.get())?;
        let text = error["message"].as_str().unwrap_or_default();
        bail!("EVM JSON-RPC error {}: {text}", error["code"]);
    }
    answer
        .remove("result")
        .filter(|r| r.get() != "null")
        .with_context(|| format!("no EVM transaction found with hash {hash}"))
}
