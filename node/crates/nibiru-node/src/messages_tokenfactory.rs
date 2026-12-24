//! The messages of x/tokenfactory, which the contract registered for that role
//! executes, and the bank operations that it asks for in return.

use nibiru_node_fees::{
    bech32_address, check_recipient, module_address, validate_denom, Accounts,
    Bank, Coin, GasKv, NativeBank, TxGas, U256,
};
use nibiru_node_store::{apply, store_key, Overlay};
use nibiru_node_types::{AnyMsg, Event, ExecResult, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{
    self as wasm, encode_address, keys, sdk, wasm::UNKNOWN_MSG, Code, Ctx,
    State, WasmHost,
};
use nibiru_std::proto::cosmos::bank::v1beta1 as bank;
use nibiru_std::proto::cosmos::base::v1beta1::Coin as ProtoCoin;
use nibiru_std::proto::nibiru::tokenfactory as proto;
use prost::Message;
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;

use crate::messages::{
    account, action, decode, json_coin, object, parse_address, valid_coins,
};
use crate::messages_gov::INVALID_SIGNER;
use crate::mint::event;
use crate::tx::go_json;

pub(crate) const TOKENFACTORY: &str = "x/tokenfactory";
const MODULE: &str = "tokenfactory";

/// Go's `contractGasCap`, for a message without a gas limit.
const CALL_GAS: u64 = 1_000_000_000;

const fn code(code: u32, text: &'static str) -> Code {
    Code {
        codespace: MODULE,
        code,
        text,
    }
}

const INVALID_DENOM: Code = code(3, "invalid token factory denom");
const INVALID_CREATOR: Code = code(4, "invalid creator");
const INVALID_SENDER: Code = code(8, "invalid msg sender");
const INVALID_PARAMS: Code = code(9, "invalid module params");
const NO_ADMIN: Code = code(10, "failed to find admin for denom");
const UNAUTHORIZED: Code = code(12, "sender must be admin");
const BLOCKED_ADDRESS: Code = code(13, "blocked address");

/// A checked message as the call that the Go node's adapter makes.
struct Call {
    /// The signer as the message has it, and its bytes.
    sender: String,
    signer: Vec<u8>,
    json: String,
    /// The denom whose admin must be the sender, and the error if it is not.
    admin_of: Option<(String, Code)>,
    /// Why Go fails the message after that check.
    refusal: Option<wasm::Error>,
    event: Option<Event>,
    data: Vec<u8>,
}

impl Call {
    fn new(sender: String, signer: Vec<u8>, json: String) -> Self {
        Self {
            sender,
            signer,
            json,
            admin_of: None,
            refusal: None,
            event: None,
            data: vec![],
        }
    }
}

/// Bank metadata, which Go writes to the contract without its empty fields.
#[derive(Default, Deserialize, Serialize)]
#[serde(default)]
pub(crate) struct Metadata {
    #[serde(skip_serializing_if = "String::is_empty")]
    description: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    denom_units: Vec<DenomUnit>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub base: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    display: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    symbol: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    uri: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    uri_hash: String,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default)]
struct DenomUnit {
    #[serde(skip_serializing_if = "String::is_empty")]
    denom: String,
    #[serde(skip_serializing_if = "is_zero")]
    exponent: u32,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    aliases: Vec<String>,
}

fn is_zero(number: &u32) -> bool {
    *number == 0
}

impl From<bank::Metadata> for Metadata {
    fn from(m: bank::Metadata) -> Self {
        let unit = |u: bank::DenomUnit| DenomUnit {
            denom: u.denom,
            exponent: u.exponent,
            aliases: u.aliases,
        };
        Self {
            description: m.description,
            denom_units: m.denom_units.into_iter().map(unit).collect(),
            base: m.base,
            display: m.display,
            name: m.name,
            symbol: m.symbol,
            uri: m.uri,
            uri_hash: m.uri_hash,
        }
    }
}

impl From<Metadata> for bank::Metadata {
    fn from(m: Metadata) -> Self {
        let unit = |u: DenomUnit| bank::DenomUnit {
            denom: u.denom,
            exponent: u.exponent,
            aliases: u.aliases,
        };
        Self {
            description: m.description,
            denom_units: m.denom_units.into_iter().map(unit).collect(),
            base: m.base,
            display: m.display,
            name: m.name,
            symbol: m.symbol,
            uri: m.uri,
            uri_hash: m.uri_hash,
        }
    }
}

impl Metadata {
    /// The JSON in an event, which has the empty fields too.
    fn event_json(&self) -> String {
        let units = self.denom_units.iter().map(|unit| {
            object(&[
                ("denom", go_json(&unit.denom)),
                ("exponent", unit.exponent.to_string()),
                ("aliases", go_json(&unit.aliases)),
            ])
        });
        let units = units.collect::<Vec<_>>().join(",");
        object(&[
            ("description", go_json(&self.description)),
            ("denom_units", format!("[{units}]")),
            ("base", go_json(&self.base)),
            ("display", go_json(&self.display)),
            ("name", go_json(&self.name)),
            ("symbol", go_json(&self.symbol)),
            ("uri", go_json(&self.uri)),
            ("uri_hash", go_json(&self.uri_hash)),
        ])
    }

    pub(crate) fn save(self, store: &mut dyn KvWrite) -> wasm::Result<()> {
        let key = [&[1], self.base.as_bytes()].concat();
        let record = bank::Metadata::from(self).encode_to_vec();
        Ok(store.set(&store_key("bank", &key), &record)?)
    }

    /// `Metadata.Validate` of Go's bank.
    pub(crate) fn validate(&self) -> Result<(), String> {
        for (name, text) in [("name", &self.name), ("symbol", &self.symbol)] {
            if text.trim().is_empty() {
                return Err(format!("{name} field cannot be blank"));
            }
        }
        validate_denom(&self.base)
            .map_err(|e| format!("invalid metadata base denom: {e}"))?;
        validate_denom(&self.display)
            .map_err(|e| format!("invalid metadata display denom: {e}"))?;
        let mut last: Option<&DenomUnit> = None;
        for (i, unit) in self.denom_units.iter().enumerate() {
            let denom = &unit.denom;
            match last {
                None if *denom != self.base => {
                    return Err(format!(
                        "metadata's first denomination unit must be the one \
                         with base denom '{}'",
                        self.base
                    ))
                }
                None if unit.exponent != 0 => {
                    return Err(format!(
                        "the exponent for base denomination unit {} must be 0",
                        self.base
                    ))
                }
                Some(last) if last.exponent >= unit.exponent => {
                    return Err(
                        "denom units should be sorted asc by exponent".into()
                    )
                }
                _ => {}
            }
            last = Some(unit);
            if self.denom_units[..i].iter().any(|u| u.denom == *denom) {
                return Err(format!("duplicate denomination unit {denom}"));
            }
            validate_denom(denom)
                .map_err(|e| format!("invalid denom unit: {e}"))?;
            for (i, alias) in unit.aliases.iter().enumerate() {
                if unit.aliases[..i].contains(alias) {
                    return Err(format!(
                        "duplicate denomination unit alias {alias}"
                    ));
                }
                if alias.trim().is_empty() {
                    return Err(format!(
                        "alias for denom unit {denom} cannot be blank"
                    ));
                }
            }
        }
        if !self.denom_units.iter().any(|u| u.denom == self.display) {
            return Err(format!(
                "metadata must contain a denomination unit with display \
                 denom '{}'",
                self.display
            ));
        }
        Ok(())
    }
}

/// `DenomStr.Validate`: "tf/{creator}/{subdenom}".
fn validate_factory_denom(denom: &str) -> Result<(), String> {
    let parts: Vec<_> = denom.split('/').collect();
    match parts[..] {
        ["tf", creator, subdenom]
            if !creator.is_empty() && !subdenom.is_empty() =>
        {
            Ok(())
        }
        _ => Err(format!(
            "denom format error: expected \"tf/{{creator-bech32}}/{{subdenom}}\", got {denom}"
        )),
    }
}

/// A valid coin above zero.
fn coin(coin: &Option<ProtoCoin>) -> wasm::Result<Coin> {
    let coins = coin.as_ref().map(std::slice::from_ref).unwrap_or_default();
    valid_coins(coins)?
        .and_then(|mut coins| coins.pop())
        .ok_or_else(|| sdk::INVALID_COINS.wrap(format!("{coin:?}")))
}

fn factory_coin(proto: &Option<ProtoCoin>) -> wasm::Result<Coin> {
    let coin = coin(proto)?;
    validate_factory_denom(&coin.denom).map_err(wasm::Error::undefined)?;
    Ok(coin)
}

fn sender(text: &str) -> wasm::Result<Vec<u8>> {
    account(&format!("invalid sender ({text})"), text)
}

/// The account to mint to or burn from: the sender if the field is empty.
fn other_account(
    text: String,
    name: &str,
    sender: &str,
) -> wasm::Result<String> {
    if text.is_empty() {
        return Ok(sender.into());
    }
    account(&format!("invalid {name} ({text})"), &text)?;
    Ok(text)
}

/// Refuses module accounts and blocked accounts.
fn check_account(address: &[u8], what: &str) -> wasm::Result<()> {
    let text = bech32_address(address);
    // Gov's is the only module account that may receive coins.
    if check_recipient(address, &text).is_err()
        || address == module_address("gov")
    {
        return Err(BLOCKED_ADDRESS
            .wrap(format!("failed to {what} module account {text}")));
    }
    Ok(())
}

/// Go's `burnSource`.
fn burn_source(denom: &str, from: &str) -> wasm::Result<Vec<u8>> {
    validate_factory_denom(denom).map_err(wasm::Error::undefined)?;
    let from = parse_address(from, "nibi").map_err(wasm::Error::undefined)?;
    check_account(&from, "burn from")?;
    Ok(from)
}

fn typed_event(name: &str, attributes: &[(&str, String)]) -> Option<Event> {
    Some(event(&format!("nibiru.tokenfactory.v1.{name}"), attributes))
}

/// Refuses what Go's `ValidateBasic` refuses, and returns whether this module
/// has the message.
pub(crate) fn validate(msg: &AnyMsg) -> wasm::Result<bool> {
    Ok(parse(msg)?.is_some())
}

fn parse(msg: &AnyMsg) -> wasm::Result<Option<Call>> {
    let Some(name) = msg.type_url.strip_prefix("/nibiru.tokenfactory.v1.")
    else {
        return Ok(None);
    };
    Ok(Some(match name {
        "MsgCreateDenom" => {
            let m: proto::MsgCreateDenom = decode(msg)?;
            let signer = parse_address(&m.sender, "nibi").map_err(|e| {
                let text = format!("{e}: sender address ({})", m.sender);
                INVALID_CREATOR.wrap(text)
            })?;
            validate_factory_denom(&format!("tf/{}/{}", m.sender, m.subdenom))
                .map_err(|e| INVALID_DENOM.wrap(e))?;
            let creator = bech32_address(&signer);
            let denom = format!("tf/{creator}/{}", m.subdenom);
            let fields = [("subdenom", go_json(&m.subdenom))];
            Call {
                event: typed_event(
                    "EventCreateDenom",
                    &[
                        ("creator", go_json(&creator)),
                        ("denom", go_json(&denom)),
                    ],
                ),
                data: proto::MsgCreateDenomResponse {
                    new_token_denom: denom,
                }
                .encode_to_vec(),
                ..Call::new(m.sender, signer, action("create_denom", &fields))
            }
        }
        "MsgChangeAdmin" => {
            let m: proto::MsgChangeAdmin = decode(msg)?;
            let signer = sender(&m.sender)?;
            let what = format!("invalid new admin ({})", m.new_admin);
            account(&what, &m.new_admin)?;
            validate_factory_denom(&m.denom).map_err(wasm::Error::undefined)?;
            let fields = [
                ("denom", go_json(&m.denom)),
                ("new_admin", go_json(&m.new_admin)),
            ];
            Call {
                event: typed_event(
                    "EventChangeAdmin",
                    &[
                        ("denom", go_json(&m.denom)),
                        ("new_admin", go_json(&m.new_admin)),
                        ("old_admin", go_json(&m.sender)),
                    ],
                ),
                admin_of: Some((m.denom, INVALID_SENDER)),
                ..Call::new(m.sender, signer, action("change_admin", &fields))
            }
        }
        "MsgUpdateModuleParams" => {
            let m: proto::MsgUpdateModuleParams = decode(msg)?;
            let what = format!("invalid authority ({})", m.authority);
            let signer = account(&what, &m.authority)?;
            let cost = m.params.unwrap_or_default().denom_creation_gas_consume;
            if cost == 0 {
                let text = "cannot set gas creation cost to zero";
                return Err(INVALID_PARAMS.wrap(text));
            }
            let cost = go_json(&cost.to_string());
            let params = object(&[("denom_creation_gas_consume", cost)]);
            let json = action("update_params", &[("params", params)]);
            let gov = encode_address(&module_address("gov"));
            let refusal = (m.authority != gov).then(|| {
                INVALID_SIGNER.wrap(format!(
                    "invalid authority; expected {gov}, got {}",
                    m.authority
                ))
            });
            Call {
                refusal,
                ..Call::new(m.authority, signer, json)
            }
        }
        "MsgMint" => {
            let m: proto::MsgMint = decode(msg)?;
            let signer = sender(&m.sender)?;
            let coin = factory_coin(&m.coin)?;
            let to = other_account(m.mint_to, "mint_to", &m.sender)?;
            let fields = [
                ("amount", go_json(&coin.amount.to_string())),
                ("denom", go_json(&coin.denom)),
                ("mint_to", go_json(&to)),
            ];
            Call {
                event: typed_event(
                    "EventMint",
                    &[
                        ("caller", go_json(&m.sender)),
                        ("coin", go_json(&json_coin(&coin))),
                        ("to_addr", go_json(&to)),
                    ],
                ),
                data: proto::MsgMintResponse { mint_to: to }.encode_to_vec(),
                admin_of: Some((coin.denom, UNAUTHORIZED)),
                ..Call::new(m.sender, signer, action("mint", &fields))
            }
        }
        "MsgBurn" => {
            let m: proto::MsgBurn = decode(msg)?;
            let signer = sender(&m.sender)?;
            let coin = factory_coin(&m.coin)?;
            let from = other_account(m.burn_from, "burn_from", &m.sender)?;
            let fields = [
                ("amount", go_json(&coin.amount.to_string())),
                ("burn_from", go_json(&from)),
                ("denom", go_json(&coin.denom)),
            ];
            Call {
                event: typed_event(
                    "EventBurn",
                    &[
                        ("caller", go_json(&m.sender)),
                        ("coin", go_json(&json_coin(&coin))),
                        ("from_addr", go_json(&from)),
                    ],
                ),
                refusal: burn_source(&coin.denom, &from).err(),
                admin_of: Some((coin.denom, UNAUTHORIZED)),
                ..Call::new(m.sender, signer, action("burn", &fields))
            }
        }
        "MsgBurnNative" => {
            let m: proto::MsgBurnNative = decode(msg)?;
            let signer = sender(&m.sender)?;
            let coin = coin(&m.coin)?;
            let fields = [
                ("amount", go_json(&coin.amount.to_string())),
                ("denom", go_json(&coin.denom)),
            ];
            Call::new(m.sender, signer, action("burn_native", &fields))
        }
        "MsgSetDenomMetadata" => {
            let m: proto::MsgSetDenomMetadata = decode(msg)?;
            let signer = sender(&m.sender)?;
            let metadata = Metadata::from(m.metadata.unwrap_or_default());
            metadata.validate().map_err(wasm::Error::undefined)?;
            let fields = [("metadata", go_json(&metadata))];
            Call {
                event: typed_event(
                    "EventSetDenomMetadata",
                    &[
                        ("caller", go_json(&m.sender)),
                        ("denom", go_json(&metadata.base)),
                        ("metadata", metadata.event_json()),
                    ],
                ),
                admin_of: Some((metadata.base, UNAUTHORIZED)),
                ..Call::new(
                    m.sender,
                    signer,
                    action("set_denom_metadata", &fields),
                )
            }
        }
        "MsgSudoSetDenomMetadata" => {
            let m: proto::MsgSudoSetDenomMetadata = decode(msg)?;
            let signer = sender(&m.sender)?;
            let metadata = Metadata::from(m.metadata.unwrap_or_default());
            metadata.validate().map_err(|e| {
                wasm::Error::undefined(format!("MetadataError: {e}"))
            })?;
            let fields = [("metadata", go_json(&metadata))];
            let json = action("sudo_set_denom_metadata", &fields);
            Call::new(m.sender, signer, json)
        }
        _ => return Ok(None),
    }))
}

/// Runs a message whose signer was checked. `None` is a message of another
/// module. After an error nothing is written, and the gas is used.
pub(crate) fn run(
    host: &WasmHost,
    ctx: &Ctx,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    msg: &AnyMsg,
) -> wasm::Result<Option<ExecResult>> {
    let Some(call) = parse(msg)? else {
        return Ok(None);
    };
    // Go's adapter looks here for the contract without gas.
    let Some(contract) = store.get(&keys::x_contract(TOKENFACTORY))? else {
        return Ok(None);
    };
    let before = gas.used();
    if let Some((denom, mismatch)) = &call.admin_of {
        let key = admin_key(&contract, denom);
        let changes = mismatch.code == INVALID_SENDER.code;
        let admin = GasKv::new(store, gas).get(&key)?.ok_or_else(|| {
            let text = format!("denom not found: {denom}");
            // Go wraps the error of this message twice.
            let again = format!("{text}: {}", NO_ADMIN.text);
            NO_ADMIN.wrap(if changes { again } else { text })
        })?;
        let admin: String = serde_json::from_slice(&admin).map_err(|e| {
            wasm::Error::Store(format!("corrupt admin of {denom}: {e}"))
        })?;
        if admin != call.sender {
            let sender = &call.sender;
            return Err(mismatch.wrap(if changes {
                format!(
                    "only the current admin can set a new admin: \
                     current admin ({admin}), sender ({sender})"
                )
            } else {
                format!("sender ({sender}), admin ({admin})")
            }));
        }
    }
    if let Some(refusal) = call.refusal {
        return Err(refusal);
    }
    let limit = gas.limit().saturating_sub(gas.used()).min(CALL_GAS);
    let mut meter = TxGas::finite(limit);
    let mut branch = Overlay::new(&*store as &dyn KvRead);
    let result = GasKv::new(&mut branch, &mut meter)
        .get(&keys::x_contract(TOKENFACTORY))
        .map_err(Into::into)
        .and_then(|_| {
            let state = &mut State {
                store: &mut branch,
                gas: &mut meter,
                events: &mut vec![],
            };
            let json = call.json.as_bytes();
            host.call_role(ctx, state, &contract, Some(&call.signer), json)
        });
    gas.consume(meter.used().min(limit))?;
    let (_, mut events) = result.map_err(|error| match error {
        wasm::Error::OutOfGas => wasm::Error::undefined(format!(
            "{TOKENFACTORY} callback exceeded gas limit {limit}"
        )),
        error => error,
    })?;
    apply(branch.into_batch(), store)?;
    events.extend(call.event);
    Ok(Some(ExecResult {
        data: call.data,
        events,
        gas_used: gas.used() - before,
    }))
}

/// The contract's record of a denom's admin.
fn admin_key(contract: &[u8], denom: &str) -> Vec<u8> {
    [
        &keys::contract_store(contract)[..],
        b"\0\x06admins",
        denom.as_bytes(),
    ]
    .concat()
}

#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum BankMessage {
    Mint {
        denom: String,
        amount: String,
        to: String,
    },
    Burn {
        denom: String,
        amount: String,
        from: String,
    },
    SetDenomMetadata {
        metadata: Metadata,
    },
}

/// The module's address. Go creates the account when a chain lacks it.
fn ensure_account(store: &mut dyn KvWrite) -> wasm::Result<[u8; 20]> {
    Ok(Accounts::ensure_module(
        store,
        MODULE,
        &["minter", "burner"],
    )?)
}

/// A coin list never holds a zero, as in Go.
fn coins(denom: &str, amount: &str) -> wasm::Result<Vec<Coin>> {
    validate_denom(denom).map_err(wasm::Error::undefined)?;
    let amount = U256::from_str_radix(amount, 10).map_err(|_| {
        wasm::Error::undefined(format!("invalid amount {amount:?}"))
    })?;
    if amount.is_zero() {
        return Ok(vec![]);
    }
    Ok(vec![Coin::new(denom, amount)])
}

/// Performs a bank operation for the contract while it runs a message of
/// `signer`. It mints only denoms of the token factory, and other coins burn
/// only from the signer.
pub(crate) fn apply_bank_message(
    signer: &[u8],
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    events: &mut Vec<Event>,
    msg: &RawValue,
) -> wasm::Result<()> {
    let msg: BankMessage = serde_json::from_str(msg.get())
        .map_err(|e| UNKNOWN_MSG.wrap(e.to_string()))?;
    let store = &mut GasKv::new(store, gas);
    match msg {
        BankMessage::Mint { denom, amount, to } => {
            let coins = coins(&denom, &amount)?;
            validate_factory_denom(&denom).map_err(wasm::Error::undefined)?;
            let to =
                parse_address(&to, "nibi").map_err(wasm::Error::undefined)?;
            check_account(&to, "mint to")?;
            let module = ensure_account(store)?;
            events.extend(NativeBank.mint(store, &module, &coins)?);
            events.extend(NativeBank.send(store, &module, &to, &coins)?);
        }
        BankMessage::Burn {
            denom,
            amount,
            from,
        } => {
            let coins = coins(&denom, &amount)?;
            let from = if from == bech32_address(signer) {
                signer.to_vec()
            } else {
                burn_source(&denom, &from)?
            };
            let module = ensure_account(store)?;
            events.extend(NativeBank.send(store, &from, &module, &coins)?);
            // Go reads the account again to burn.
            ensure_account(store)?;
            events.extend(NativeBank.burn(store, &module, &coins)?);
        }
        BankMessage::SetDenomMetadata { metadata } => metadata.save(store)?,
    }
    Ok(())
}

#[cfg(test)]
#[path = "messages_tokenfactory_test.rs"]
mod tests;
