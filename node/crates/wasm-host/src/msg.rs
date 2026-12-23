//! The module's messages: x/wasm/keeper/msg_server.go and types/tx.go.

use nibiru_node_fees::{validate_coins, validate_denom, Coin, TxGas, U256};
use nibiru_node_store::{apply, Overlay};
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
use crate::proto::*;
use crate::{address, gojson, keys};

pub(crate) const TYPE_PREFIX: &str = "/cosmwasm.wasm.v1.";
const MAX_LABEL: usize = 128;
const MAX_SALT: usize = 64;
const MAX_CODE_IDS: usize = 50;

fn parse_address(text: &str, field: &'static str) -> Result<Vec<u8>> {
    address::decode(text).map_err(|e| Error::undefined(e).wrap(field))
}

/// The admin in canonical text, or empty for none.
fn parse_admin(text: &str) -> Result<String> {
    if text.is_empty() {
        return Ok(String::new());
    }
    Ok(address::encode(&parse_address(text, "admin")?))
}

fn parse_funds(
    funds: &[nibiru_std::proto::cosmos::base::v1beta1::Coin],
) -> Result<Vec<Coin>> {
    let invalid = |e: &dyn std::fmt::Display| {
        sdk::INVALID_COINS.wrap(format!("funds: {e}"))
    };
    let mut coins = vec![];
    for coin in funds {
        // An amount this rejects fails to decode in Go, or is not positive.
        let amount = Some(coin.amount.as_str())
            .filter(|a| !a.is_empty() && a.bytes().all(|b| b.is_ascii_digit()))
            .and_then(|a| U256::from_str_radix(a, 10).ok())
            .ok_or_else(|| {
                invalid(&format!("coin {} amount is not positive", coin.denom))
            })?;
        coins.push(Coin {
            denom: coin.denom.clone(),
            amount,
        });
    }
    // Go words the check of a list's first coin differently.
    if let Some(first) = coins.first().filter(|coin| coin.amount.is_zero()) {
        if validate_denom(&first.denom).is_ok() {
            return Err(invalid(&format!(
                "coin {first} amount is not positive"
            )));
        }
    }
    validate_coins(&coins).map_err(|e| invalid(&e))?;
    Ok(coins)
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

fn check_label(label: &str) -> Result<()> {
    let result = if label.is_empty() {
        Err(wasm::EMPTY.wrap("is required"))
    } else if label.len() > MAX_LABEL {
        Err(wasm::LIMIT
            .wrap(format!("cannot be longer than {MAX_LABEL} characters")))
    } else if label != label.trim() {
        Err(wasm::INVALID.wrap("label must not start/end with whitespaces"))
    } else if !label.chars().all(is_printable) {
        Err(wasm::INVALID.wrap("label must have printable characters only"))
    } else {
        Ok(())
    };
    result.map_err(|e| e.wrap("label"))
}

/// Go's `unicode.IsPrint`: Rust escapes the same characters in debug text,
/// other than spaces. After the `a`, a combining mark is not escaped.
fn is_printable(c: char) -> bool {
    let escaped = || format!("a{c}").escape_debug().to_string().contains("\\u{");
    c == ' ' || !(c.is_whitespace() || c.is_control() || escaped())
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

impl WasmHost {
    fn policy(&self, ctx: &Ctx, sender: &str) -> Policy {
        if sender == self.authority {
            Policy::Gov
        } else {
            ctx.policy
        }
    }

    fn check_authority(&self, authority: &str) -> Result<()> {
        if authority != self.authority {
            return Err(wasm::INVALID.wrap(format!(
                "invalid authority; expected {}, got {authority}",
                self.authority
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
        change: impl FnOnce(&mut Vec<String>),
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
        fn read<M: Message + Default>(bytes: &[u8]) -> Result<M> {
            M::decode(bytes).map_err(|e| {
                wasm::INVALID_MSG
                    .wrap(format!("Cannot unpack proto message: {e}"))
            })
        }
        // The sender must sign. `field` names the address in errors.
        let sign = |text: &str, field: &'static str| -> Result<Vec<u8>> {
            let sender = parse_address(text, field)?;
            if sender != signer {
                return Err(
                    sdk::UNAUTHORIZED.wrap("contract doesn't have permission")
                );
            }
            Ok(sender)
        };
        let done = Ok(vec![]);
        match name {
            "MsgStoreCode" => {
                let msg: MsgStoreCode = read(bytes)?;
                let sender = parse_address(&msg.sender, "sender")?;
                check_code(&msg.wasm_byte_code)?;
                check_permission(&msg.instantiate_permission)?;
                sign(&msg.sender, "sender")?;
                let (code_id, checksum) = self.store_code(
                    ctx,
                    state,
                    &sender,
                    &msg.wasm_byte_code,
                    msg.instantiate_permission,
                    self.policy(ctx, &msg.sender),
                )?;
                Ok(MsgStoreCodeResponse { code_id, checksum }.encode_to_vec())
            }
            "MsgInstantiateContract" => {
                let msg: MsgInstantiateContract = read(bytes)?;
                parse_address(&msg.sender, "sender")?;
                check_code_id(msg.code_id)?;
                check_label(&msg.label)?;
                let funds = parse_funds(&msg.funds)?;
                let admin = parse_admin(&msg.admin)?;
                check_payload(&msg.msg)?;
                let creator = sign(&msg.sender, "sender")?;
                let (contract, data) = self.instantiate(
                    ctx,
                    state,
                    Instantiate {
                        code_id: msg.code_id,
                        creator: &creator,
                        admin: &admin,
                        msg: &msg.msg,
                        label: &msg.label,
                        funds: &funds,
                        address: AddressKind::Classic,
                    },
                    self.policy(ctx, &msg.sender),
                )?;
                Ok(MsgInstantiateContractResponse {
                    address: address::encode(&contract),
                    data: data.unwrap_or_default(),
                }
                .encode_to_vec())
            }
            "MsgInstantiateContract2" => {
                let msg: MsgInstantiateContract2 = read(bytes)?;
                parse_address(&msg.sender, "sender")?;
                check_code_id(msg.code_id)?;
                check_label(&msg.label)?;
                let funds = parse_funds(&msg.funds)?;
                let admin = parse_admin(&msg.admin)?;
                check_payload(&msg.msg)?;
                if msg.salt.is_empty() {
                    return Err(wasm::EMPTY.wrap("is required").wrap("salt"));
                }
                if msg.salt.len() > MAX_SALT {
                    return Err(wasm::LIMIT
                        .wrap(format!(
                            "cannot be longer than {MAX_SALT} characters"
                        ))
                        .wrap("salt"));
                }
                let creator = sign(&msg.sender, "sender")?;
                let (contract, data) = self.instantiate(
                    ctx,
                    state,
                    Instantiate {
                        code_id: msg.code_id,
                        creator: &creator,
                        admin: &admin,
                        msg: &msg.msg,
                        label: &msg.label,
                        funds: &funds,
                        address: AddressKind::Predictable {
                            salt: &msg.salt,
                            fix_msg: msg.fix_msg,
                        },
                    },
                    self.policy(ctx, &msg.sender),
                )?;
                Ok(MsgInstantiateContract2Response {
                    address: address::encode(&contract),
                    data: data.unwrap_or_default(),
                }
                .encode_to_vec())
            }
            "MsgExecuteContract" => {
                let msg: MsgExecuteContract = read(bytes)?;
                parse_address(&msg.sender, "sender")?;
                let contract = parse_address(&msg.contract, "contract")?;
                let funds = parse_funds(&msg.funds)?;
                check_payload(&msg.msg)?;
                let sender = sign(&msg.sender, "sender")?;
                let data = self
                    .execute(ctx, state, &contract, &sender, &msg.msg, &funds)?;
                Ok(MsgExecuteContractResponse {
                    data: data.unwrap_or_default(),
                }
                .encode_to_vec())
            }
            "MsgMigrateContract" => {
                let msg: MsgMigrateContract = read(bytes)?;
                check_code_id(msg.code_id)?;
                parse_address(&msg.sender, "sender")?;
                let contract = parse_address(&msg.contract, "contract")?;
                check_payload(&msg.msg)?;
                let sender = sign(&msg.sender, "sender")?;
                let data = self.migrate(
                    ctx,
                    state,
                    &contract,
                    &sender,
                    msg.code_id,
                    &msg.msg,
                    self.policy(ctx, &msg.sender),
                )?;
                Ok(MsgMigrateContractResponse {
                    data: data.unwrap_or_default(),
                }
                .encode_to_vec())
            }
            "MsgUpdateAdmin" => {
                let msg: MsgUpdateAdmin = read(bytes)?;
                parse_address(&msg.sender, "sender")?;
                let contract = parse_address(&msg.contract, "contract")?;
                let admin = address::encode(&parse_address(
                    &msg.new_admin,
                    "new admin",
                )?);
                if msg.sender.eq_ignore_ascii_case(&msg.new_admin) {
                    return Err(
                        wasm::INVALID.wrap("new admin is the same as the old")
                    );
                }
                let sender = sign(&msg.sender, "sender")?;
                let policy = self.policy(ctx, &msg.sender);
                self.set_admin(state, &contract, &sender, &admin, policy)?;
                done
            }
            "MsgClearAdmin" => {
                let msg: MsgClearAdmin = read(bytes)?;
                parse_address(&msg.sender, "sender")?;
                let contract = parse_address(&msg.contract, "contract")?;
                let sender = sign(&msg.sender, "sender")?;
                let policy = self.policy(ctx, &msg.sender);
                self.set_admin(state, &contract, &sender, "", policy)?;
                done
            }
            "MsgUpdateContractLabel" => {
                let msg: MsgUpdateContractLabel = read(bytes)?;
                parse_address(&msg.sender, "sender")?;
                check_label(&msg.new_label)?;
                let contract = parse_address(&msg.contract, "contract")?;
                let sender = sign(&msg.sender, "sender")?;
                let policy = self.policy(ctx, &msg.sender);
                self.set_label(
                    state,
                    &contract,
                    &sender,
                    &msg.new_label,
                    policy,
                )?;
                done
            }
            "MsgUpdateInstantiateConfig" => {
                let msg: MsgUpdateInstantiateConfig = read(bytes)?;
                parse_address(&msg.sender, "sender")?;
                check_code_id(msg.code_id)?;
                check_permission(&msg.new_instantiate_permission)?;
                let config =
                    msg.new_instantiate_permission.ok_or_else(|| {
                        sdk::INVALID_REQUEST
                            .wrap("instantiate permission is required")
                    })?;
                let sender = sign(&msg.sender, "sender")?;
                let policy = self.policy(ctx, &msg.sender);
                self.set_access_config(
                    state,
                    msg.code_id,
                    &sender,
                    config,
                    policy,
                )?;
                done
            }
            "MsgUpdateParams" => {
                let msg: MsgUpdateParams = read(bytes)?;
                parse_address(&msg.authority, "authority")?;
                msg.params.validate()?;
                sign(&msg.authority, "authority")?;
                self.check_authority(&msg.authority)?;
                self.set_params(state, &msg.params)?;
                done
            }
            "MsgPinCodes" => {
                let msg: MsgPinCodes = read(bytes)?;
                parse_address(&msg.authority, "authority")?;
                check_code_ids(&msg.code_ids)?;
                sign(&msg.authority, "authority")?;
                self.check_authority(&msg.authority)?;
                msg.code_ids
                    .iter()
                    .try_for_each(|id| self.pin_code(state, *id))?;
                done
            }
            "MsgUnpinCodes" => {
                let msg: MsgUnpinCodes = read(bytes)?;
                parse_address(&msg.authority, "authority")?;
                check_code_ids(&msg.code_ids)?;
                sign(&msg.authority, "authority")?;
                self.check_authority(&msg.authority)?;
                msg.code_ids
                    .iter()
                    .try_for_each(|id| self.unpin_code(state, *id))?;
                done
            }
            "MsgSudoContract" => {
                let msg: MsgSudoContract = read(bytes)?;
                parse_address(&msg.authority, "authority")?;
                let contract = parse_address(&msg.contract, "contract")?;
                check_payload(&msg.msg)?;
                sign(&msg.authority, "authority")?;
                self.check_authority(&msg.authority)?;
                let data = self.sudo(ctx, state, &contract, &msg.msg)?;
                Ok(MsgSudoContractResponse {
                    data: data.unwrap_or_default(),
                }
                .encode_to_vec())
            }
            "MsgStoreAndInstantiateContract" => {
                let msg: MsgStoreAndInstantiateContract = read(bytes)?;
                parse_address(&msg.authority, "authority")?;
                check_label(&msg.label)?;
                let funds = parse_funds(&msg.funds)?;
                let admin = parse_admin(&msg.admin)?;
                let proof = [&msg.source, &msg.builder].map(|s| s.is_empty());
                if proof.contains(&true)
                    && (proof != [true; 2] || !msg.code_hash.is_empty())
                {
                    return Err(Error::undefined(
                        "source and builder are required",
                    )
                    .wrap("code verification info"));
                }
                check_payload(&msg.msg)?;
                check_code(&msg.wasm_byte_code)?;
                check_permission(&msg.instantiate_permission)?;
                let creator = sign(&msg.authority, "authority")?;
                let policy = self.policy(ctx, &msg.authority);
                let (code_id, _) = self.store_code(
                    ctx,
                    state,
                    &creator,
                    &msg.wasm_byte_code,
                    msg.instantiate_permission,
                    policy,
                )?;
                let (contract, data) = self.instantiate(
                    ctx,
                    state,
                    Instantiate {
                        code_id,
                        creator: &creator,
                        admin: &admin,
                        msg: &msg.msg,
                        label: &msg.label,
                        funds: &funds,
                        address: AddressKind::Classic,
                    },
                    policy,
                )?;
                Ok(MsgStoreAndInstantiateContractResponse {
                    address: address::encode(&contract),
                    data: data.unwrap_or_default(),
                }
                .encode_to_vec())
            }
            "MsgStoreAndMigrateContract" => {
                let msg: MsgStoreAndMigrateContract = read(bytes)?;
                parse_address(&msg.authority, "authority")?;
                let contract = parse_address(&msg.contract, "contract")?;
                check_payload(&msg.msg)?;
                check_code(&msg.wasm_byte_code)?;
                check_permission(&msg.instantiate_permission)?;
                let caller = sign(&msg.authority, "authority")?;
                let policy = self.policy(ctx, &msg.authority);
                let (code_id, checksum) = self.store_code(
                    ctx,
                    state,
                    &caller,
                    &msg.wasm_byte_code,
                    msg.instantiate_permission,
                    policy,
                )?;
                let data = self.migrate(
                    ctx, state, &contract, &caller, code_id, &msg.msg, policy,
                )?;
                Ok(MsgStoreAndMigrateContractResponse {
                    code_id,
                    checksum,
                    data: data.unwrap_or_default(),
                }
                .encode_to_vec())
            }
            "MsgAddCodeUploadParamsAddresses" => {
                let msg: MsgAddCodeUploadParamsAddresses = read(bytes)?;
                parse_address(&msg.authority, "authority")?;
                validate_addresses(&msg.addresses)?;
                sign(&msg.authority, "authority")?;
                self.check_authority(&msg.authority)?;
                self.change_upload_addresses(state, |addresses| {
                    for new in msg.addresses {
                        if !addresses.contains(&new) {
                            addresses.push(new);
                        }
                    }
                })?;
                done
            }
            "MsgRemoveCodeUploadParamsAddresses" => {
                let msg: MsgRemoveCodeUploadParamsAddresses = read(bytes)?;
                parse_address(&msg.authority, "authority")?;
                validate_addresses(&msg.addresses)?;
                sign(&msg.authority, "authority")?;
                self.check_authority(&msg.authority)?;
                self.change_upload_addresses(state, |addresses| {
                    addresses.retain(|a| !msg.addresses.contains(a))
                })?;
                done
            }
            _ => Err(wasm::INVALID_MSG.wrap(format!(
                "Cannot unpack proto message with type URL: {TYPE_PREFIX}{name}"
            ))),
        }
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
        let signer = parse_address(sender, "sender")?;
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
        let contract = parse_address(contract, "contract")?;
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
