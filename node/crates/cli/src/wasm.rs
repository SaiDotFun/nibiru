//! `tx wasm` and `query wasm`.

use std::fs;
use std::io::Write as _;
use std::os::unix::fs::OpenOptionsExt;
use std::path::{Path, PathBuf};

use anyhow::{anyhow, bail, ensure, Context as _, Result};
use base64::prelude::{Engine, BASE64_STANDARD};
use clap::{Args, Subcommand};
use nibiru_node_fees::bech32_address;
use nibiru_std::proto::cosmos::authz::v1beta1::{Grant as AuthzGrant, MsgGrant};
use prost::Message;
use prost_types::{Any, Timestamp};
use serde_json::value::RawValue;
use sha2::{Digest, Sha256};

use crate::bank::coins_json;
use crate::coin::parse_coins;
use crate::io::Io;
use crate::output::{go_json, object};
use crate::proto_json::any;
use crate::pubkey::parse_address;
use crate::query::{QueryFlags, WasmPageFlags};
use crate::tx::{TxContext, TxFlags};

const MAX_LABEL: usize = 128;
const MAX_SALT: usize = 64;
const MAX_CODE: usize = 800 * 1024;
const MAX_ADDRESSES: usize = 50;

#[derive(Subcommand)]
pub enum WasmTx {
    /// Upload a wasm binary
    #[command(visible_aliases = ["upload", "st", "s"])]
    Store {
        file: PathBuf,
        #[command(flatten)]
        access: AccessFlags,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Instantiate a wasm contract
    #[command(visible_aliases = ["start", "init", "inst", "i"])]
    Instantiate {
        code_id: u64,
        init_args: String,
        #[command(flatten)]
        contract: ContractFlags,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Instantiate a wasm contract with predictable address
    Instantiate2 {
        code_id: u64,
        init_args: String,
        /// Hexadecimal, unless a flag says otherwise
        salt: String,
        /// An optional flag to include the json_encoded_init_args for the predictable address generation mode
        #[arg(long)]
        fix_msg: bool,
        #[command(flatten)]
        encoding: Encoding,
        #[command(flatten)]
        contract: ContractFlags,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Execute a command on a wasm contract
    #[command(visible_aliases = ["run", "call", "exec", "ex", "e"])]
    Execute {
        contract: String,
        message: String,
        /// Coins to send to the contract along with command
        #[arg(long, default_value = "")]
        amount: String,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Migrate a wasm contract to a new code version
    #[command(visible_aliases = ["update", "mig", "m"])]
    Migrate {
        contract: String,
        code_id: u64,
        message: String,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Set new admin for a contract
    #[command(visible_aliases = ["new-admin", "admin", "set-adm", "sa"])]
    SetContractAdmin {
        contract: String,
        new_admin: String,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Clears admin for a contract to prevent further migrations
    #[command(visible_aliases = ["clear-admin", "clr-adm"])]
    ClearContractAdmin {
        contract: String,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Update instantiate config for a codeID
    UpdateInstantiateConfig {
        code_id: u64,
        #[command(flatten)]
        access: AccessFlags,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Set new label for a contract
    SetContractLabel {
        contract: String,
        label: String,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Grant a authz permission
    #[command(subcommand)]
    Grant(Grant),
}

#[derive(Subcommand)]
pub enum Grant {
    /// Grant authorization to interact with a contract on behalf of you
    Contract {
        grantee: String,
        /// execution or migration
        message_type: String,
        contract: String,
        #[command(flatten)]
        limits: GrantLimits,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Grant authorization to upload contract code on behalf of you
    StoreCode {
        grantee: String,
        /// CODE_HASH:PERMISSION, where the permission is everybody, nobody, * or addresses
        #[arg(required = true)]
        grants: Vec<String>,
        /// The Unix timestamp
        #[arg(long, default_value_t = 0)]
        expiration: i64,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
}

#[derive(Args)]
pub struct GrantLimits {
    /// Allowed msg keys
    #[arg(long)]
    allow_msg_keys: Vec<String>,
    /// Allowed raw msgs
    #[arg(long)]
    allow_raw_msgs: Vec<String>,
    /// Allow all messages
    #[arg(long)]
    allow_all_messages: bool,
    /// Maximal number of calls to the contract
    #[arg(long, default_value_t = 0)]
    max_calls: u64,
    /// Maximal amount of tokens transferable to the contract
    #[arg(long, default_value = "")]
    max_funds: String,
    /// Don't allow token transfer
    #[arg(long)]
    no_token_transfer: bool,
    /// The Unix timestamp
    #[arg(long, default_value_t = 0)]
    expiration: i64,
}

#[derive(Args)]
pub struct AccessFlags {
    /// Everybody can instantiate a contract from the code, optional
    #[arg(long, default_value = "")]
    instantiate_everybody: String,
    /// Nobody except the governance process can instantiate a contract from the code, optional
    #[arg(long, default_value = "")]
    instantiate_nobody: String,
    /// Any of the addresses can instantiate a contract from the code, optional
    #[arg(long)]
    instantiate_anyof_addresses: Vec<String>,
}

#[derive(Args)]
pub struct ContractFlags {
    /// Coins to send to the contract during instantiation
    #[arg(long, default_value = "")]
    amount: String,
    /// A human-readable name for this contract in lists
    #[arg(long, default_value = "")]
    label: String,
    /// Address or key name of an admin
    #[arg(long, default_value = "")]
    admin: String,
    /// You must set this explicitly if you don't want an admin
    #[arg(long)]
    no_admin: bool,
}

/// How an argument encodes bytes.
#[derive(Args)]
pub struct Encoding {
    /// ascii encoded argument
    #[arg(long)]
    ascii: bool,
    /// hex encoded argument
    #[arg(long)]
    hex: bool,
    /// base64 encoded argument
    #[arg(long)]
    b64: bool,
}

impl Encoding {
    fn decode(&self, text: &str, default_hex: bool) -> Result<Vec<u8>> {
        match (self.ascii, self.hex, self.b64) {
            (false, false, false) if default_hex => Ok(hex::decode(text)?),
            (false, true, false) => Ok(hex::decode(text)?),
            (false, false, true) => Ok(BASE64_STANDARD.decode(text)?),
            (_, false, false) => Ok(text.into()),
            _ => bail!("multiple decoding flags used"),
        }
    }
}

#[derive(Subcommand)]
pub enum WasmQuery {
    /// List all wasm bytecode on the chain
    #[command(visible_aliases = ["list-codes", "codes", "lco"])]
    ListCode {
        #[command(flatten)]
        page: WasmPageFlags,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// List wasm all bytecode on the chain for given code id
    #[command(visible_aliases = ["list-contracts-by-code", "list-contracts", "contracts", "lca"])]
    ListContractByCode {
        code_id: u64,
        #[command(flatten)]
        page: WasmPageFlags,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Downloads wasm bytecode for given code id
    #[command(visible_aliases = ["source-code", "source"])]
    Code {
        code_id: u64,
        output_file: PathBuf,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Prints out metadata of a code id
    CodeInfo {
        code_id: u64,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Prints out metadata of a contract given its address
    #[command(visible_aliases = ["meta", "c"])]
    Contract {
        address: String,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Prints out the code history for a contract given its address
    #[command(visible_aliases = ["history", "hist", "ch"])]
    ContractHistory {
        address: String,
        #[command(flatten)]
        page: WasmPageFlags,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Querying commands for the wasm module
    #[command(subcommand, visible_aliases = ["state", "cs", "s"])]
    ContractState(ContractState),
    /// List all pinned code ids
    Pinned {
        #[command(flatten)]
        page: WasmPageFlags,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Query the current wasm parameters
    Params {
        #[command(flatten)]
        query: QueryFlags,
    },
    /// List all contracts by creator
    ListContractsByCreator {
        creator: String,
        #[command(flatten)]
        page: WasmPageFlags,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Build contract address
    #[command(visible_alias = "address")]
    BuildAddress {
        code_hash: String,
        creator: String,
        salt: String,
        /// Required when set as fixed
        init_args: Option<String>,
    },
}

#[derive(Subcommand)]
pub enum ContractState {
    /// Prints out all internal state of a contract given its address
    All {
        address: String,
        #[command(flatten)]
        page: WasmPageFlags,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Prints out internal state for key of a contract given its address
    Raw {
        address: String,
        key: String,
        #[command(flatten)]
        encoding: Encoding,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Calls contract with given address with query data and prints the returned result
    Smart {
        address: String,
        message: String,
        #[command(flatten)]
        encoding: Encoding,
        #[command(flatten)]
        query: QueryFlags,
    },
}

/// Go reads each list flag as a line of CSV, so an item with a quote or comma,
/// such as JSON, is quoted: `"{""a"":1}"`.
fn comma_separated(flags: &[String]) -> Result<Vec<String>> {
    let mut items = vec![];
    for flag in flags.iter().filter(|f| !f.is_empty()) {
        let mut rest = Some(flag.as_str());
        while let Some(text) = rest {
            let Some(mut quoted) = text.strip_prefix('"') else {
                let (item, tail) = match text.split_once(',') {
                    Some((item, tail)) => (item, Some(tail)),
                    None => (text, None),
                };
                ensure!(!item.contains('"'), "bare \" in non-quoted-field");
                items.push(item.into());
                rest = tail;
                continue;
            };
            let mut item = String::new();
            loop {
                let (part, tail) = quoted.split_once('"').context("missing \" in quoted-field")?;
                item.push_str(part);
                match tail.strip_prefix('"') {
                    Some(tail) => {
                        item.push('"');
                        quoted = tail;
                    }
                    None => {
                        rest = match tail {
                            "" => None,
                            tail => Some(tail.strip_prefix(',').context("extraneous \" in field")?),
                        };
                        break;
                    }
                }
            }
            items.push(item);
        }
    }
    Ok(items)
}

fn is_json(text: &str) -> bool {
    serde_json::from_str::<&RawValue>(text).is_ok()
}

fn check_message(json: &str) -> Result<()> {
    ensure!(is_json(json), "payload msg: invalid");
    Ok(())
}

fn check_code_id(code_id: u64) -> Result<()> {
    ensure!(code_id != 0, "code id is required: invalid request");
    Ok(())
}

fn check_label(label: &str) -> Result<()> {
    ensure!(!label.is_empty(), "label: is required: empty");
    ensure!(
        label.len() <= MAX_LABEL,
        "label: cannot be longer than {MAX_LABEL} characters: exceeds limit"
    );
    ensure!(label == label.trim(), "label: label must not start/end with whitespaces: invalid");
    let printable = |c: char| !c.is_control() && (c == ' ' || !c.is_whitespace());
    ensure!(
        label.chars().all(printable),
        "label: label must have printable characters only: invalid"
    );
    Ok(())
}

fn check_salt(salt: &[u8]) -> Result<()> {
    ensure!(!salt.is_empty(), "salt: is required: empty");
    ensure!(
        salt.len() <= MAX_SALT,
        "salt: cannot be longer than {MAX_SALT} characters: exceeds limit"
    );
    Ok(())
}

fn only_these(addresses: &[String]) -> Result<String> {
    ensure!(
        addresses.len() <= MAX_ADDRESSES,
        "total number of addresses is greater than {MAX_ADDRESSES}: invalid request"
    );
    let mut known = vec![];
    for address in addresses {
        let address =
            bech32_address(&parse_address(address).with_context(|| format!("parse {address:?}"))?);
        ensure!(!known.contains(&address), "duplicate addresses: duplicate");
        known.push(address);
    }
    Ok(object(&[("permission", go_json("AnyOfAddresses")), ("addresses", go_json(&known))]))
}

fn permission(name: &str) -> String {
    object(&[("permission", go_json(name))])
}

impl AccessFlags {
    /// `null` without any of the flags.
    fn json(&self) -> Result<String> {
        let addresses = comma_separated(&self.instantiate_anyof_addresses)?;
        if !addresses.is_empty() {
            return only_these(&addresses);
        }
        let is_set = |text: &str, who: &str| match text {
            "" | "0" | "f" | "F" | "false" | "FALSE" | "False" => Ok(false),
            "1" | "t" | "T" | "true" | "TRUE" | "True" => Ok(true),
            _ => Err(anyhow!("boolean value expected for instantiate by {who}: {text}")),
        };
        if is_set(&self.instantiate_everybody, "everybody")? {
            return Ok(permission("Everybody"));
        }
        if is_set(&self.instantiate_nobody, "nobody")? {
            return Ok(permission("Nobody"));
        }
        Ok("null".into())
    }
}

/// The code as sent, which is always compressed.
fn compressed(code: Vec<u8>) -> Result<Vec<u8>> {
    if code.starts_with(b"\0asm") {
        let mut gzip = flate2::write::GzEncoder::new(vec![], flate2::Compression::best());
        gzip.write_all(&code)?;
        return Ok(gzip.finish()?);
    }
    ensure!(code.starts_with(b"\x1f\x8b\x08"), "invalid input file. Use wasm binary or gzip");
    Ok(code)
}

fn send(context: &mut TxContext, name: &str, fields: &[(&str, String)], io: &mut Io) -> Result<()> {
    let message = [&[("sender", go_json(&context.sender()))], fields].concat();
    context.run(vec![any(&format!("cosmwasm.wasm.v1.{name}"), &message)?], io)
}

/// The fields that both ways to instantiate share.
fn instantiation(
    context: &mut TxContext,
    code_id: u64,
    init_args: String,
    flags: &ContractFlags,
    io: &mut Io,
) -> Result<Vec<(&'static str, String)>> {
    let funds = parse_coins(&flags.amount).context("amount")?;
    ensure!(!flags.label.is_empty(), "label is required on all contracts");
    ensure!(
        !flags.admin.is_empty() || flags.no_admin,
        "you must set an admin or explicitly pass --no-admin to make it immutible (wasmd issue \
         #719)"
    );
    ensure!(
        flags.admin.is_empty() || !flags.no_admin,
        "you set an admin and passed --no-admin, those cannot both be true"
    );
    let admin = match (flags.no_admin, parse_address(&flags.admin)) {
        (true, _) => String::new(),
        (_, Ok(address)) => bech32_address(&address),
        (_, Err(_)) => {
            let record = context.keyring.key(&flags.admin, io).context("admin")?;
            bech32_address(&crate::keyring::address(&record)?)
        }
    };
    check_code_id(code_id)?;
    check_label(&flags.label)?;
    check_message(&init_args)?;
    Ok(vec![
        ("admin", go_json(&admin)),
        ("code_id", go_json(&code_id.to_string())),
        ("label", go_json(&flags.label)),
        ("msg", init_args),
        ("funds", coins_json(&funds)),
    ])
}

pub fn run_tx(command: WasmTx, home: &Path, io: &mut Io) -> Result<()> {
    match command {
        WasmTx::Store { file, access, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            let code = fs::read(&file).with_context(|| format!("open {}", file.display()))?;
            let code = compressed(code)?;
            ensure!(
                code.len() <= MAX_CODE,
                "code bytes cannot be longer than {MAX_CODE} bytes: exceeds limit: invalid request"
            );
            let fields = [
                ("wasm_byte_code", go_json(&BASE64_STANDARD.encode(code))),
                ("instantiate_permission", access.json()?),
            ];
            send(&mut context, "MsgStoreCode", &fields, io)
        }
        WasmTx::Instantiate { code_id, init_args, contract, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            let fields = instantiation(&mut context, code_id, init_args, &contract, io)?;
            send(&mut context, "MsgInstantiateContract", &fields, io)
        }
        WasmTx::Instantiate2 { code_id, init_args, salt, fix_msg, encoding, contract, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            let salt = encoding.decode(&salt, true).context("salt")?;
            let mut fields = instantiation(&mut context, code_id, init_args, &contract, io)?;
            check_salt(&salt)?;
            fields.push(("salt", go_json(&BASE64_STANDARD.encode(salt))));
            fields.push(("fix_msg", fix_msg.to_string()));
            send(&mut context, "MsgInstantiateContract2", &fields, io)
        }
        WasmTx::Execute { contract, message, amount, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            let funds = parse_coins(&amount)?;
            parse_address(&contract).context("contract")?;
            check_message(&message)?;
            let fields =
                [("contract", go_json(&contract)), ("msg", message), ("funds", coins_json(&funds))];
            send(&mut context, "MsgExecuteContract", &fields, io)
        }
        WasmTx::Migrate { contract, code_id, message, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            check_code_id(code_id)?;
            parse_address(&contract).context("contract")?;
            check_message(&message)?;
            let fields = [
                ("contract", go_json(&contract)),
                ("code_id", go_json(&code_id.to_string())),
                ("msg", message),
            ];
            send(&mut context, "MsgMigrateContract", &fields, io)
        }
        WasmTx::SetContractAdmin { contract, new_admin, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            parse_address(&contract).context("contract")?;
            let address = parse_address(&new_admin).context("new admin")?;
            ensure!(address != context.from, "new admin is the same as the old: invalid");
            let fields = [("new_admin", go_json(&new_admin)), ("contract", go_json(&contract))];
            send(&mut context, "MsgUpdateAdmin", &fields, io)
        }
        WasmTx::ClearContractAdmin { contract, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            parse_address(&contract).context("contract")?;
            send(&mut context, "MsgClearAdmin", &[("contract", go_json(&contract))], io)
        }
        WasmTx::UpdateInstantiateConfig { code_id, access, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            let permission = access.json()?;
            check_code_id(code_id)?;
            ensure!(permission != "null", "instantiate permission is required: invalid request");
            let fields = [
                ("code_id", go_json(&code_id.to_string())),
                ("new_instantiate_permission", permission),
            ];
            send(&mut context, "MsgUpdateInstantiateConfig", &fields, io)
        }
        WasmTx::SetContractLabel { contract, label, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            check_label(&label)?;
            parse_address(&contract).context("contract")?;
            let fields = [("new_label", go_json(&label)), ("contract", go_json(&contract))];
            send(&mut context, "MsgUpdateContractLabel", &fields, io)
        }
        WasmTx::Grant(Grant::Contract { grantee, message_type, contract, limits, tx }) => {
            let context = TxContext::new(*tx, home, io)?;
            let kind = match &*message_type {
                "execution" => "ContractExecutionAuthorization",
                "migration" => "ContractMigrationAuthorization",
                other => bail!("{other} authorization type not supported"),
            };
            ensure!(limits.expiration != 0, "expiration must be set");
            let grant = ContractGrant {
                contract: bech32_address(&parse_address(&contract)?),
                limit: Some(limits.limit()?),
                filter: Some(limits.filter()?),
            };
            let grants = ContractAuthorization { grants: vec![grant] };
            let authorization = Any {
                type_url: format!("/cosmwasm.wasm.v1.{kind}"),
                value: grants.encode_to_vec(),
            };
            grant_to(context, &grantee, authorization, limits.expiration, io)
        }
        WasmTx::Grant(Grant::StoreCode { grantee, grants, expiration, tx }) => {
            let context = TxContext::new(*tx, home, io)?;
            let grants = grants.iter().map(|g| code_grant(g)).collect::<Result<Vec<_>>>()?;
            let grants = [("grants", format!("[{}]", grants.join(",")))];
            let authorization = any("cosmwasm.wasm.v1.StoreCodeAuthorization", &grants)?;
            grant_to(context, &grantee, authorization, expiration, io)
        }
    }
}

#[derive(Clone, PartialEq, Message)]
struct ContractAuthorization {
    #[prost(message, repeated, tag = "1")]
    grants: Vec<ContractGrant>,
}

#[derive(Clone, PartialEq, Message)]
struct ContractGrant {
    #[prost(string, tag = "1")]
    contract: String,
    #[prost(message, optional, tag = "2")]
    limit: Option<Any>,
    #[prost(message, optional, tag = "3")]
    filter: Option<Any>,
}

impl GrantLimits {
    fn limit(&self) -> Result<Any> {
        let calls = go_json(&self.max_calls.to_string());
        let funds = || Ok::<_, anyhow::Error>(coins_json(&parse_coins(&self.max_funds)?));
        let (name, fields) =
            match (!self.max_funds.is_empty(), self.max_calls != 0, self.no_token_transfer) {
                (true, true, false) => (
                    "CombinedLimit",
                    vec![("calls_remaining", calls), ("amounts", funds().context("max funds")?)],
                ),
                (true, false, false) => {
                    ("MaxFundsLimit", vec![("amounts", funds().context("max funds")?)])
                }
                (false, true, true) => ("MaxCallsLimit", vec![("remaining", calls)]),
                _ => bail!("invalid limit setup"),
            };
        any(&format!("cosmwasm.wasm.v1.{name}"), &fields)
    }

    fn filter(&self) -> Result<Any> {
        let keys = comma_separated(&self.allow_msg_keys)?;
        let messages = comma_separated(&self.allow_raw_msgs)?;
        let (name, fields) =
            match (self.allow_all_messages, !keys.is_empty(), !messages.is_empty()) {
                (true, false, false) => ("AllowAllMessagesFilter", vec![]),
                (false, true, false) => {
                    ("AcceptedMessageKeysFilter", vec![("keys", go_json(&keys))])
                }
                (false, false, true) => {
                    messages.iter().try_for_each(|m| check_message(m))?;
                    let messages = format!("[{}]", messages.join(","));
                    ("AcceptedMessagesFilter", vec![("messages", messages)])
                }
                (false, false, false) => bail!("invalid filter setup"),
                _ => bail!("cannot set more than one filter within one grant"),
            };
        any(&format!("cosmwasm.wasm.v1.{name}"), &fields)
    }
}

fn code_grant(text: &str) -> Result<String> {
    let (hash, who) = text.split_once(':').context("invalid format")?;
    ensure!(!who.contains(':'), "invalid format");
    let permission = match who {
        "*" => "null".into(),
        "nobody" => permission("Nobody"),
        "everybody" => permission("Everybody"),
        list => only_these(&list.split(',').map(String::from).collect::<Vec<_>>())?,
    };
    // Go puts the text of the hash here, not its bytes.
    let hash = go_json(&BASE64_STANDARD.encode(hash));
    Ok(object(&[("code_hash", hash), ("instantiate_permission", permission)]))
}

fn grant_to(
    mut context: TxContext,
    grantee: &str,
    authorization: Any,
    expiration: i64,
    io: &mut Io,
) -> Result<()> {
    let grantee = parse_address(grantee)?;
    ensure!(
        grantee != context.from,
        "cannot be self-grant: grantee and granter should be different"
    );
    let expiration = (expiration != 0).then_some(Timestamp { seconds: expiration, nanos: 0 });
    let message = MsgGrant {
        granter: context.sender(),
        grantee: bech32_address(&grantee),
        grant: Some(AuthzGrant { authorization: Some(authorization), expiration }),
    };
    let type_url = "/cosmos.authz.v1beta1.MsgGrant".into();
    context.run(vec![Any { type_url, value: message.encode_to_vec() }], io)
}

/// The address of a contract made with `instantiate2`.
fn predictable_address(checksum: &[u8], creator: &[u8], salt: &[u8], init_args: &[u8]) -> Vec<u8> {
    let mut hash = Sha256::new();
    hash.update(Sha256::digest(b"module"));
    hash.update(b"wasm\0");
    for part in [checksum, creator, salt, init_args] {
        hash.update((part.len() as u64).to_be_bytes());
        hash.update(part);
    }
    hash.finalize().to_vec()
}

pub fn run_query(command: WasmQuery, home: &Path, io: &mut Io) -> Result<()> {
    let path = |method: &str| format!("/cosmwasm.wasm.v1.Query/{method}");
    let known = |address: &str| parse_address(address).map(|_| ("address", go_json(address)));
    let code_id = |id: u64| ("code_id", go_json(&id.to_string()));
    match command {
        WasmQuery::ListCode { page, query } => {
            query.print(&path("Codes"), &object(&[("pagination", page.json()?)]), home, io)
        }
        WasmQuery::ListContractByCode { code_id: id, page, query } => {
            ensure!(id != 0, "empty code id");
            let request = object(&[code_id(id), ("pagination", page.json()?)]);
            query.print(&path("ContractsByCode"), &request, home, io)
        }
        WasmQuery::Code { code_id: id, output_file, query } => {
            let data = query.bytes(&path("Code"), &object(&[code_id(id)]), "data", home)?;
            ensure!(!data.is_empty(), "contract not found");
            writeln!(io.out, "Downloading wasm code to {}", output_file.display())?;
            fs::OpenOptions::new()
                .write(true)
                .create(true)
                .truncate(true)
                .mode(0o600)
                .open(&output_file)
                .and_then(|mut file| file.write_all(&data))
                .with_context(|| format!("open {}", output_file.display()))
        }
        WasmQuery::CodeInfo { code_id: id, query } => {
            query.print_field(&path("Code"), &object(&[code_id(id)]), "code_info", home, io)
        }
        WasmQuery::Contract { address, query } => {
            query.print(&path("ContractInfo"), &object(&[known(&address)?]), home, io)
        }
        WasmQuery::ContractHistory { address, page, query } => {
            let request = object(&[known(&address)?, ("pagination", page.json()?)]);
            query.print(&path("ContractHistory"), &request, home, io)
        }
        WasmQuery::ContractState(ContractState::All { address, page, query }) => {
            let request = object(&[known(&address)?, ("pagination", page.json()?)]);
            query.print(&path("AllContractState"), &request, home, io)
        }
        WasmQuery::ContractState(ContractState::Raw { address, key, encoding, query }) => {
            let key = go_json(&BASE64_STANDARD.encode(encoding.decode(&key, true)?));
            let request = object(&[known(&address)?, ("query_data", key)]);
            query.print(&path("RawContractState"), &request, home, io)
        }
        WasmQuery::ContractState(ContractState::Smart { address, message, encoding, query }) => {
            ensure!(!message.is_empty(), "query data must not be empty");
            let message = encoding.decode(&message, false).context("decode query")?;
            let message = String::from_utf8(message).ok().filter(|m| is_json(m));
            let message = message.context("query data must be json")?;
            let request = object(&[known(&address)?, ("query_data", message)]);
            query.print(&path("SmartContractState"), &request, home, io)
        }
        WasmQuery::Pinned { page, query } => {
            query.print(&path("PinnedCodes"), &object(&[("pagination", page.json()?)]), home, io)
        }
        WasmQuery::Params { query } => {
            query.print_field(&path("Params"), "{}", "params", home, io)
        }
        WasmQuery::ListContractsByCreator { creator, page, query } => {
            parse_address(&creator)?;
            let request =
                object(&[("creator_address", go_json(&creator)), ("pagination", page.json()?)]);
            query.print(&path("ContractsByCreator"), &request, home, io)
        }
        WasmQuery::BuildAddress { code_hash, creator, salt, init_args } => {
            let checksum = hex::decode(code_hash).context("code-hash")?;
            ensure!(checksum.len() == 32, "code-hash: invalid checksum");
            let creator = parse_address(&creator).context("creator")?;
            let salt = hex::decode(salt).context("salt")?;
            check_salt(&salt)?;
            if let Some(json) = &init_args {
                ensure!(is_json(json), "init message: invalid");
            }
            let init_args = init_args.unwrap_or_default();
            let address = predictable_address(&checksum, &creator, &salt, init_args.as_bytes());
            Ok(writeln!(io.out, "{}", bech32_address(&address))?)
        }
    }
}
