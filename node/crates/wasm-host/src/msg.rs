//! The module's messages: x/wasm/keeper/msg_server.go and types/tx.go.

use nibiru_node_fees::{validate_coins, validate_denom, Coin, TxGas, U256};
use nibiru_node_store::{apply, Overlay};
use nibiru_node_tx::{canonical, Int};
use nibiru_node_types::{
    self as types, AnyMsg, BlockCtx, ExecResult, GasMeter, KvRead, KvWrite,
    Module,
};
use prost::Message;

use crate::access::{validate_addresses, validate_type, Policy};
use crate::error::{sdk, wasm, Error, Result};
use crate::host::{
    AddressKind, Ctx, Instantiate, State, WasmHost, MAX_WASM_SIZE,
};
use crate::proto::{self, *};
use crate::verification::{is_docker_ref, is_request_uri};
use crate::{address, gojson, keys};

pub(crate) const TYPE_PREFIX: &str = "/cosmwasm.wasm.v1.";
const MAX_LABEL: usize = 128;
const MAX_SALT: usize = 64;
const MAX_CODE_IDS: usize = 50;

fn parse_address(text: &[u8], field: &'static str) -> Result<Vec<u8>> {
    address::decode_bytes(text).map_err(|e| Error::undefined(e).wrap(field))
}

/// The admin in canonical text, or empty for none.
fn parse_admin(text: &[u8]) -> Result<String> {
    if text.is_empty() {
        return Ok(String::new());
    }
    Ok(address::encode(&parse_address(text, "admin")?))
}

/// Reads amounts as Go does when it decodes the message, so a bad one fails
/// before any other check.
fn read_funds(name: &str, funds: &[proto::Coin]) -> Result<Vec<(String, Int)>> {
    funds
        .iter()
        .map(|coin| {
            if coin.amount.is_empty() {
                return Err(Error::Panic("coin without an amount".into()));
            }
            Int::parse(coin.amount.as_bytes())
                // A denom that is not UTF-8 stays invalid.
                .map(|amount| {
                    (String::from_utf8_lossy(&coin.denom).into(), amount)
                })
                .ok_or_else(|| cannot_unpack(name))
        })
        .collect()
}

fn check_funds(funds: Vec<(String, Int)>) -> Result<Vec<Coin>> {
    let invalid = |e: String| sdk::INVALID_COINS.wrap(format!("funds: {e}"));
    // Go words the check of a list's first coin differently.
    if let Some((denom, amount)) = funds.first() {
        if validate_denom(denom).is_ok()
            && (amount.negative || amount.abs.is_zero())
        {
            return Err(invalid(format!(
                "coin {amount}{denom} amount is not positive"
            )));
        }
    }
    let coins: Vec<Coin> = funds
        .into_iter()
        .map(|(denom, amount)| Coin {
            denom,
            // Zero fails the check below, as a negative amount must.
            amount: if amount.negative {
                U256::ZERO
            } else {
                amount.abs
            },
        })
        .collect();
    validate_coins(&coins).map_err(invalid)?;
    Ok(coins)
}

/// Go's error for a message it cannot decode. It has no further detail.
fn cannot_unpack(name: &str) -> Error {
    wasm::INVALID_MSG.wrap(format!(
        "Cannot unpack proto message with type URL: {TYPE_PREFIX}{name}"
    ))
}

fn check_payload(msg: &[u8]) -> Result<()> {
    if gojson::is_valid(msg) {
        Ok(())
    } else {
        Err(wasm::INVALID.wrap("payload msg"))
    }
}

fn check_code_id(id: u64) -> Result<()> {
    if id == 0 {
        return Err(sdk::INVALID_REQUEST.wrap("code id is required"));
    }
    Ok(())
}

fn check_code(code: &[u8]) -> Result<()> {
    let problem = if code.is_empty() {
        "is required: empty".into()
    } else if code.len() > MAX_WASM_SIZE {
        format!("cannot be longer than {MAX_WASM_SIZE} bytes: exceeds limit")
    } else {
        return Ok(());
    };
    Err(sdk::INVALID_REQUEST.wrap(format!("code bytes {problem}")))
}

fn check_permission(config: &Option<AccessConfig>) -> Result<()> {
    match config {
        Some(config) => config
            .validate()
            .map_err(|e| e.wrap("instantiate permission")),
        None => Ok(()),
    }
}

fn check_label(label: &[u8]) -> Result<()> {
    let result =
        if label.is_empty() {
            Err(wasm::EMPTY.wrap("is required"))
        } else if label.len() > MAX_LABEL {
            Err(wasm::LIMIT
                .wrap(format!("cannot be longer than {MAX_LABEL} characters")))
        } else {
            match std::str::from_utf8(label) {
                Ok(text) if text != text.trim() => Err(wasm::INVALID
                    .wrap("label must not start/end with whitespaces")),
                Ok(text) if text.chars().all(is_printable) => Ok(()),
                _ => Err(wasm::INVALID
                    .wrap("label must have printable characters only")),
            }
        };
    result.map_err(|e| e.wrap("label"))
}

/// Go's `unicode.IsPrint`: Rust escapes the same characters in debug text,
/// other than spaces. After the `a`, a combining mark is not escaped. A test
/// compares every character, because a new compiler could change this.
fn is_printable(c: char) -> bool {
    let escaped = || format!("a{c}").escape_debug().to_string().contains("\\u{");
    c == ' ' || !(c.is_whitespace() || c.is_control() || escaped())
}

fn check_salt(salt: &[u8]) -> Result<()> {
    if salt.is_empty() {
        return Err(wasm::EMPTY.wrap("is required").wrap("salt"));
    }
    if salt.len() > MAX_SALT {
        return Err(wasm::LIMIT
            .wrap(format!("cannot be longer than {MAX_SALT} characters"))
            .wrap("salt"));
    }
    Ok(())
}

/// Either none of the three is set, or all are valid.
fn check_source(
    source: &[u8],
    builder: &[u8],
    code_hash: Option<&[u8]>,
) -> Result<()> {
    let no_hash = code_hash.is_none_or(<[u8]>::is_empty);
    if source.is_empty() && builder.is_empty() && no_hash {
        return Ok(());
    }
    let problem = if source.is_empty() {
        "source is required"
    } else if !is_request_uri(source) {
        "source"
    } else if builder.is_empty() {
        "builder is required"
    } else if !is_docker_ref(builder) {
        "builder"
    } else if code_hash.is_none() {
        "code hash is required"
    } else {
        return Ok(());
    };
    Err(Error::undefined(problem).wrap("code verification info"))
}

fn check_code_ids(ids: &[u64]) -> Result<()> {
    let invalid = |message| Err(sdk::INVALID_REQUEST.wrap(message));
    if ids.is_empty() {
        return invalid("empty code ids");
    }
    if ids.len() > MAX_CODE_IDS {
        return invalid("total number of code ids is greater than 50");
    }
    let unique: std::collections::BTreeSet<_> = ids.iter().collect();
    if unique.len() != ids.len() {
        return invalid("duplicate code ids");
    }
    Ok(())
}

impl Params {
    fn validate(&self) -> Result<()> {
        validate_type(self.instantiate_default_permission)
            .map_err(|e| e.wrap("instantiate default permission"))?;
        self.code_upload_access
            .validate()
            .map_err(|e| e.wrap("upload access"))
    }
}

/// Go's `ValidateBasic`: the checks that need no state, in Go's order.
pub trait ValidateBasic: Message + Default {
    fn validate_basic(&self) -> Result<()>;
    /// The one account that must sign.
    fn signer(&self) -> &[u8];
    /// The type's name within `cosmwasm.wasm.v1`.
    fn name(&self) -> &'static str;
}

macro_rules! validate {
    ($($name:ident($msg:ident) signed by $signer:ident { $($check:expr;)* })*) => {$(
        impl ValidateBasic for $name {
            fn validate_basic(&self) -> Result<()> {
                let $msg = self;
                $($check?;)*
                Ok(())
            }
            fn signer(&self) -> &[u8] {
                &self.$signer
            }
            fn name(&self) -> &'static str {
                stringify!($name)
            }
        }
    )*};
}

validate! {
    MsgStoreCode(m) signed by sender {
        parse_address(&m.sender, "sender");
        check_code(&m.wasm_byte_code);
        check_permission(&m.instantiate_permission);
    }
    MsgInstantiateContract(m) signed by sender {
        read_funds(m.name(), &m.funds);
        parse_address(&m.sender, "sender");
        check_code_id(m.code_id);
        check_label(&m.label);
        check_funds(read_funds(m.name(), &m.funds)?);
        parse_admin(&m.admin);
        check_payload(&m.msg);
    }
    MsgInstantiateContract2(m) signed by sender {
        read_funds(m.name(), &m.funds);
        parse_address(&m.sender, "sender");
        check_code_id(m.code_id);
        check_label(&m.label);
        check_funds(read_funds(m.name(), &m.funds)?);
        parse_admin(&m.admin);
        check_payload(&m.msg);
        check_salt(&m.salt);
    }
    MsgExecuteContract(m) signed by sender {
        read_funds(m.name(), &m.funds);
        parse_address(&m.sender, "sender");
        parse_address(&m.contract, "contract");
        check_funds(read_funds(m.name(), &m.funds)?);
        check_payload(&m.msg);
    }
    MsgMigrateContract(m) signed by sender {
        check_code_id(m.code_id);
        parse_address(&m.sender, "sender");
        parse_address(&m.contract, "contract");
        check_payload(&m.msg);
    }
    MsgUpdateAdmin(m) signed by sender {
        parse_address(&m.sender, "sender");
        parse_address(&m.contract, "contract");
        parse_address(&m.new_admin, "new admin");
        if m.sender.eq_ignore_ascii_case(&m.new_admin) {
            Err(wasm::INVALID.wrap("new admin is the same as the old"))
        } else {
            Ok(())
        };
    }
    MsgClearAdmin(m) signed by sender {
        parse_address(&m.sender, "sender");
        parse_address(&m.contract, "contract");
    }
    MsgUpdateContractLabel(m) signed by sender {
        parse_address(&m.sender, "sender");
        check_label(&m.new_label);
        parse_address(&m.contract, "contract");
    }
    MsgUpdateInstantiateConfig(m) signed by sender {
        parse_address(&m.sender, "sender");
        check_code_id(m.code_id);
        m.new_instantiate_permission.as_ref().ok_or_else(|| {
            sdk::INVALID_REQUEST.wrap("instantiate permission is required")
        });
        check_permission(&m.new_instantiate_permission);
    }
    MsgUpdateParams(m) signed by authority {
        parse_address(&m.authority, "authority");
        m.params.validate();
    }
    MsgPinCodes(m) signed by authority {
        parse_address(&m.authority, "authority");
        check_code_ids(&m.code_ids);
    }
    MsgUnpinCodes(m) signed by authority {
        parse_address(&m.authority, "authority");
        check_code_ids(&m.code_ids);
    }
    MsgSudoContract(m) signed by authority {
        parse_address(&m.authority, "authority");
        parse_address(&m.contract, "contract");
        check_payload(&m.msg);
    }
    MsgStoreAndInstantiateContract(m) signed by authority {
        read_funds(m.name(), &m.funds);
        parse_address(&m.authority, "authority");
        check_label(&m.label);
        check_funds(read_funds(m.name(), &m.funds)?);
        parse_admin(&m.admin);
        check_source(&m.source, &m.builder, m.code_hash.as_deref());
        check_payload(&m.msg);
        check_code(&m.wasm_byte_code);
        check_permission(&m.instantiate_permission);
    }
    MsgStoreAndMigrateContract(m) signed by authority {
        parse_address(&m.authority, "authority");
        parse_address(&m.contract, "contract");
        check_payload(&m.msg);
        check_code(&m.wasm_byte_code);
        check_permission(&m.instantiate_permission);
    }
    MsgAddCodeUploadParamsAddresses(m) signed by authority {
        parse_address(&m.authority, "authority");
        validate_addresses(&m.addresses);
    }
    MsgRemoveCodeUploadParamsAddresses(m) signed by authority {
        parse_address(&m.authority, "authority");
        validate_addresses(&m.addresses);
    }
}

/// Decodes and checks one message.
fn read<M: ValidateBasic>(name: &str, bytes: &[u8]) -> Result<M> {
    let bytes = canonical(&format!("{}{name}", &TYPE_PREFIX[1..]), bytes)
        .map_err(|_| cannot_unpack(name))?;
    let msg = M::decode(bytes.as_slice()).map_err(|_| cannot_unpack(name))?;
    msg.validate_basic()?;
    Ok(msg)
}

/// Calls `$run` with the type of the message `$name`.
macro_rules! with_message_type {
    ($name:expr, $run:ident, $unknown:expr) => {
        match $name {
            "MsgStoreCode" => $run!(MsgStoreCode),
            "MsgInstantiateContract" => $run!(MsgInstantiateContract),
            "MsgInstantiateContract2" => $run!(MsgInstantiateContract2),
            "MsgExecuteContract" => $run!(MsgExecuteContract),
            "MsgMigrateContract" => $run!(MsgMigrateContract),
            "MsgUpdateAdmin" => $run!(MsgUpdateAdmin),
            "MsgClearAdmin" => $run!(MsgClearAdmin),
            "MsgUpdateContractLabel" => $run!(MsgUpdateContractLabel),
            "MsgUpdateInstantiateConfig" => $run!(MsgUpdateInstantiateConfig),
            "MsgUpdateParams" => $run!(MsgUpdateParams),
            "MsgPinCodes" => $run!(MsgPinCodes),
            "MsgUnpinCodes" => $run!(MsgUnpinCodes),
            "MsgSudoContract" => $run!(MsgSudoContract),
            "MsgStoreAndInstantiateContract" => {
                $run!(MsgStoreAndInstantiateContract)
            }
            "MsgStoreAndMigrateContract" => $run!(MsgStoreAndMigrateContract),
            "MsgAddCodeUploadParamsAddresses" => {
                $run!(MsgAddCodeUploadParamsAddresses)
            }
            "MsgRemoveCodeUploadParamsAddresses" => {
                $run!(MsgRemoveCodeUploadParamsAddresses)
            }
            _ => $unknown,
        }
    };
}

/// Checks a message of this module without running it, as Go does when a
/// transaction arrives. Returns the address that must sign.
pub fn validate_message(msg: &AnyMsg) -> Result<Vec<u8>> {
    let name = msg.type_url.strip_prefix(TYPE_PREFIX).unwrap_or_default();
    macro_rules! check {
        ($type:ty) => {
            address::decode_bytes(read::<$type>(name, &msg.value)?.signer())
                .map_err(Error::undefined)
        };
    }
    with_message_type!(name, check, Err(cannot_unpack(name)))
}

/// A checked message with its parsed sender, on its way to the host.
struct Call<'a, 'b> {
    ctx: &'a Ctx<'a>,
    state: &'a mut State<'b>,
    sender: Vec<u8>,
    policy: Policy,
}

/// What a message does once it is checked and signed.
trait Run: ValidateBasic {
    /// Returns the encoded response.
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>>;
}

impl Run for MsgStoreCode {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        let Call {
            ctx,
            state,
            sender,
            policy,
        } = call;
        let access = self.instantiate_permission;
        let (code_id, checksum) = host.store_code(
            ctx,
            state,
            &sender,
            &self.wasm_byte_code,
            access,
            policy,
        )?;
        Ok(MsgStoreCodeResponse { code_id, checksum }.encode_to_vec())
    }
}

impl Run for MsgInstantiateContract {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        let Call {
            ctx,
            state,
            sender,
            policy,
        } = call;
        let new = Instantiate {
            code_id: self.code_id,
            creator: &sender,
            admin: &parse_admin(&self.admin)?,
            msg: &self.msg,
            label: &text(&self.label)?,
            funds: &check_funds(read_funds(self.name(), &self.funds)?)?,
            address: AddressKind::Classic,
        };
        let (contract, data) = host.instantiate(ctx, state, new, policy)?;
        let address = address::encode(&contract);
        let data = data.unwrap_or_default();
        Ok(MsgInstantiateContractResponse { address, data }.encode_to_vec())
    }
}

impl Run for MsgInstantiateContract2 {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        let Call {
            ctx,
            state,
            sender,
            policy,
        } = call;
        let new = Instantiate {
            code_id: self.code_id,
            creator: &sender,
            admin: &parse_admin(&self.admin)?,
            msg: &self.msg,
            label: &text(&self.label)?,
            funds: &check_funds(read_funds(self.name(), &self.funds)?)?,
            address: AddressKind::Predictable {
                salt: &self.salt,
                fix_msg: self.fix_msg,
            },
        };
        let (contract, data) = host.instantiate(ctx, state, new, policy)?;
        let address = address::encode(&contract);
        let data = data.unwrap_or_default();
        Ok(MsgInstantiateContract2Response { address, data }.encode_to_vec())
    }
}

impl Run for MsgExecuteContract {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        let contract = parse_address(&self.contract, "contract")?;
        let funds = check_funds(read_funds(self.name(), &self.funds)?)?;
        let Call {
            ctx, state, sender, ..
        } = call;
        let data =
            host.execute(ctx, state, &contract, &sender, &self.msg, &funds)?;
        let data = data.unwrap_or_default();
        Ok(MsgExecuteContractResponse { data }.encode_to_vec())
    }
}

impl Run for MsgMigrateContract {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        let contract = parse_address(&self.contract, "contract")?;
        let Call {
            ctx,
            state,
            sender,
            policy,
        } = call;
        let (id, msg) = (self.code_id, &self.msg);
        let data =
            host.migrate(ctx, state, &contract, &sender, id, msg, policy)?;
        let data = data.unwrap_or_default();
        Ok(MsgMigrateContractResponse { data }.encode_to_vec())
    }
}

impl Run for MsgUpdateAdmin {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        let contract = parse_address(&self.contract, "contract")?;
        let admin =
            address::encode(&parse_address(&self.new_admin, "new admin")?);
        host.set_admin(
            call.state,
            &contract,
            &call.sender,
            &admin,
            call.policy,
        )?;
        Ok(vec![])
    }
}

impl Run for MsgClearAdmin {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        let contract = parse_address(&self.contract, "contract")?;
        host.set_admin(call.state, &contract, &call.sender, "", call.policy)?;
        Ok(vec![])
    }
}

impl Run for MsgUpdateContractLabel {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        let contract = parse_address(&self.contract, "contract")?;
        let label = text(&self.new_label)?;
        host.set_label(
            call.state,
            &contract,
            &call.sender,
            &label,
            call.policy,
        )?;
        Ok(vec![])
    }
}

impl Run for MsgUpdateInstantiateConfig {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        let config = self.new_instantiate_permission.unwrap_or_default();
        let id = self.code_id;
        host.set_access_config(
            call.state,
            id,
            &call.sender,
            config,
            call.policy,
        )?;
        Ok(vec![])
    }
}

impl Run for MsgUpdateParams {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        host.check_authority(&self.authority)?;
        host.set_params(call.state, &self.params)?;
        Ok(vec![])
    }
}

impl Run for MsgPinCodes {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        host.check_authority(&self.authority)?;
        self.code_ids
            .iter()
            .try_for_each(|id| host.pin_code(call.state, *id))?;
        Ok(vec![])
    }
}

impl Run for MsgUnpinCodes {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        host.check_authority(&self.authority)?;
        self.code_ids
            .iter()
            .try_for_each(|id| host.unpin_code(call.state, *id))?;
        Ok(vec![])
    }
}

impl Run for MsgSudoContract {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        host.check_authority(&self.authority)?;
        let contract = parse_address(&self.contract, "contract")?;
        let data = host.sudo(call.ctx, call.state, &contract, &self.msg)?;
        let data = data.unwrap_or_default();
        Ok(MsgSudoContractResponse { data }.encode_to_vec())
    }
}

impl Run for MsgStoreAndInstantiateContract {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        let Call {
            ctx,
            state,
            sender,
            policy,
        } = call;
        let access = self.instantiate_permission.clone();
        let (code_id, _) = host.store_code(
            ctx,
            state,
            &sender,
            &self.wasm_byte_code,
            access,
            policy,
        )?;
        let new = Instantiate {
            code_id,
            creator: &sender,
            admin: &parse_admin(&self.admin)?,
            msg: &self.msg,
            label: &text(&self.label)?,
            funds: &check_funds(read_funds(self.name(), &self.funds)?)?,
            address: AddressKind::Classic,
        };
        let (contract, data) = host.instantiate(ctx, state, new, policy)?;
        let address = address::encode(&contract);
        let data = data.unwrap_or_default();
        Ok(MsgStoreAndInstantiateContractResponse { address, data }
            .encode_to_vec())
    }
}

impl Run for MsgStoreAndMigrateContract {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        let contract = parse_address(&self.contract, "contract")?;
        let Call {
            ctx,
            state,
            sender,
            policy,
        } = call;
        let access = self.instantiate_permission;
        let (code_id, checksum) = host.store_code(
            ctx,
            state,
            &sender,
            &self.wasm_byte_code,
            access,
            policy,
        )?;
        let msg = &self.msg;
        let data =
            host.migrate(ctx, state, &contract, &sender, code_id, msg, policy)?;
        let data = data.unwrap_or_default();
        Ok(MsgStoreAndMigrateContractResponse {
            code_id,
            checksum,
            data,
        }
        .encode_to_vec())
    }
}

impl Run for MsgAddCodeUploadParamsAddresses {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        host.check_authority(&self.authority)?;
        host.change_upload_addresses(call.state, |addresses| {
            for new in self.addresses {
                if !addresses.contains(&new) {
                    addresses.push(new);
                }
            }
        })?;
        Ok(vec![])
    }
}

impl Run for MsgRemoveCodeUploadParamsAddresses {
    fn run(self, host: &WasmHost, call: Call) -> Result<Vec<u8>> {
        host.check_authority(&self.authority)?;
        host.change_upload_addresses(call.state, |addresses| {
            addresses.retain(|a| !self.addresses.contains(a))
        })?;
        Ok(vec![])
    }
}

/// Text that a check has already found to be UTF-8.
fn text(bytes: &[u8]) -> Result<String> {
    String::from_utf8(bytes.to_vec())
        .map_err(|e| Error::undefined(e.to_string()))
}

impl WasmHost {
    fn policy(&self, ctx: &Ctx, sender: &[u8]) -> Policy {
        if sender == self.authority.as_bytes() {
            Policy::Gov
        } else {
            ctx.policy
        }
    }

    fn check_authority(&self, authority: &[u8]) -> Result<()> {
        if authority != self.authority.as_bytes() {
            return Err(wasm::INVALID.wrap(format!(
                "invalid authority; expected {}, got {}",
                self.authority,
                String::from_utf8_lossy(authority)
            )));
        }
        Ok(())
    }

    fn set_params(&self, state: &mut State, params: &Params) -> Result<()> {
        params.validate()?;
        Ok(state.kv().set(&keys::params(), &params.encode_to_vec())?)
    }

    fn change_upload_addresses(
        &self,
        state: &mut State,
        change: impl FnOnce(&mut Vec<Vec<u8>>),
    ) -> Result<()> {
        let mut params = self.params(state)?;
        if params.code_upload_access.permission() != AccessType::AnyOfAddresses {
            return Err(wasm::INVALID.wrap("permission"));
        }
        change(&mut params.code_upload_access.addresses);
        self.set_params(state, &params)
    }

    /// Runs `cosmwasm.wasm.v1.{name}` and returns its encoded response.
    pub(crate) fn run_wasm_msg(
        &self,
        ctx: &Ctx,
        state: &mut State,
        signer: &[u8],
        name: &str,
        bytes: &[u8],
    ) -> Result<Vec<u8>> {
        macro_rules! run {
            ($type:ty) => {{
                let msg: $type = read(name, bytes)?;
                let sender = address::decode_bytes(msg.signer())
                    .map_err(Error::undefined)?;
                if sender != signer {
                    return Err(sdk::UNAUTHORIZED
                        .wrap("contract doesn't have permission"));
                }
                let policy = self.policy(ctx, msg.signer());
                msg.run(
                    self,
                    Call {
                        ctx,
                        state,
                        sender,
                        policy,
                    },
                )
            }};
        }
        with_message_type!(name, run, Err(cannot_unpack(name)))
    }

    /// Runs a message of this module in a transaction. The caller branches the
    /// store and records the events.
    pub fn run_message_as(
        &self,
        ctx: &Ctx,
        state: &mut State,
        signer: &[u8],
        msg: &AnyMsg,
    ) -> Result<Vec<u8>> {
        let name = msg.type_url.strip_prefix(TYPE_PREFIX).ok_or_else(|| {
            sdk::UNKNOWN_REQUEST
                .wrap(format!("can't route message {}", msg.type_url))
        })?;
        self.run_wasm_msg(ctx, state, signer, name, &msg.value)
    }
}

impl Module for WasmHost {
    fn name(&self) -> &str {
        keys::STORE
    }

    fn execute(
        &self,
        block: &BlockCtx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        sender: &str,
        msg: &AnyMsg,
    ) -> types::Result<ExecResult> {
        let before = gas.used();
        let ctx = Ctx {
            tx_index: tx_index(store, block)?,
            ..Ctx::new(block)
        };
        let signer = parse_address(sender.as_bytes(), "sender")?;
        let mut events = vec![];
        let mut branch = Overlay::new(&*store as &dyn KvRead);
        let state = &mut State {
            store: &mut branch,
            gas: &mut *gas,
            events: &mut events,
        };
        let data = self.run_message_as(&ctx, state, &signer, msg)?;
        apply(branch.into_batch(), store)?;
        Ok(ExecResult {
            data,
            events,
            gas_used: gas.used() - before,
        })
    }

    /// `path` is `smart/{address}`, and `data` the contract's query.
    fn query(
        &self,
        block: &BlockCtx,
        store: &dyn KvRead,
        path: &str,
        data: &[u8],
    ) -> types::Result<Vec<u8>> {
        /// Default gas limit of a query from outside the chain.
        const GAS_LIMIT: u64 = 3_000_000;
        let contract = path.strip_prefix("smart/").ok_or_else(|| {
            types::Error::Unsupported(format!("wasm query {path}"))
        })?;
        let contract = parse_address(contract.as_bytes(), "contract")?;
        let state = &mut State {
            store: &mut Overlay::new(store),
            gas: &mut TxGas::finite(GAS_LIMIT),
            events: &mut vec![],
        };
        Ok(self.query_smart(&Ctx::new(block), state, &contract, data)?)
    }
}

/// The running transaction's position. Ante stores the next one in the block.
fn tx_index(store: &dyn KvRead, block: &BlockCtx) -> types::Result<Option<u32>> {
    let Some(record) = store.get(&keys::tx_counter())? else {
        return Ok(None);
    };
    let corrupt = || types::Error::Store("corrupt transaction counter".into());
    let (height, next) = record.split_at_checked(8).ok_or_else(corrupt)?;
    let height = u64::from_be_bytes(height.try_into().map_err(|_| corrupt())?);
    let next = u32::from_be_bytes(next.try_into().map_err(|_| corrupt())?);
    Ok((height == block.height).then(|| next.saturating_sub(1)))
}

#[cfg(test)]
mod tests {
    use sha2::{Digest, Sha256};

    use super::*;

    /// Go's `unicode.IsPrint` over every character gives this hash.
    #[test]
    fn printable_characters_are_those_of_go() {
        let printable: Vec<u8> =
            ('\0'..=char::MAX).map(|c| is_printable(c) as u8).collect();
        assert_eq!(printable.iter().filter(|p| **p == 1).count(), 159_613);
        assert_eq!(
            hex::encode(Sha256::digest(&printable)),
            "e7ffd6a8217a5c864cd75d7e6ff0a52f972812dc7691421114fa50394ed874d7"
        );
    }

    fn code(result: Result<()>) -> String {
        match result {
            Ok(()) => "ok".into(),
            Err(Error::Panic(_)) => "panic".into(),
            Err(e) => e.redacted().unwrap(),
        }
    }

    #[test]
    fn labels_are_checked_as_bytes() {
        assert_eq!(code(check_label("a\u{300}".as_bytes())), "ok");
        assert_eq!(code(check_label(b"a\xff")), "codespace: wasm, code: 14");
        assert_eq!(code(check_label(b"")), "codespace: wasm, code: 12");
        assert_eq!(code(check_label(&[b'a'; 129])), "codespace: wasm, code: 13");
    }

    #[test]
    fn amounts_follow_go_text_rules() {
        let check = |amount: &str| {
            let coin = proto::Coin {
                denom: "unibi".into(),
                amount: amount.into(),
            };
            read_funds("Msg", &[coin])
                .and_then(check_funds)
                .map(|c| c[0].amount)
        };
        for (text, want) in [("010", 8u64), ("0x10", 16), ("1_0", 10), ("+3", 3)]
        {
            assert_eq!(check(text).unwrap(), U256::from(want), "{text}");
        }
        let failed = |text: &str| code(check(text).map(|_| ()));
        assert_eq!(failed("09"), "codespace: wasm, code: 10");
        assert_eq!(failed("-1"), "codespace: sdk, code: 10");
        assert_eq!(failed("0"), "codespace: sdk, code: 10");
        assert_eq!(failed(""), "panic");
    }

    #[test]
    fn a_source_reference_is_whole_or_absent() {
        let (uri, image) = (&b"https://a.b/c"[..], &b"a.b/c:1"[..]);
        for (source, builder, hash, good) in [
            (&b""[..], &b""[..], None, true),
            (b"", b"", Some(&b""[..]), true),
            (uri, image, Some(b"hash"), true),
            (uri, image, Some(b""), true),
            (uri, image, None, false),
            (uri, b"", Some(b"hash"), false),
            (b"", image, Some(b"hash"), false),
            (b"", b"", Some(b"hash"), false),
        ] {
            assert_eq!(check_source(source, builder, hash).is_ok(), good);
        }
    }

    #[test]
    fn messages_are_checked_without_a_host() {
        let sender = address::encode(&[1; 20]);
        let mut msg = MsgExecuteContract {
            sender: sender.clone().into(),
            contract: sender.into(),
            msg: b"{}".to_vec(),
            funds: vec![],
        };
        let check = |msg: &MsgExecuteContract| {
            let type_url = format!("{TYPE_PREFIX}MsgExecuteContract");
            validate_message(&AnyMsg {
                type_url,
                value: msg.encode_to_vec(),
            })
        };
        assert_eq!(check(&msg).unwrap(), [1; 20]);
        msg.msg = b"{".to_vec();
        assert!(check(&msg).is_err());
        let type_url = format!("{TYPE_PREFIX}MsgNope");
        assert!(validate_message(&AnyMsg {
            type_url,
            value: vec![]
        })
        .is_err());
    }
}
