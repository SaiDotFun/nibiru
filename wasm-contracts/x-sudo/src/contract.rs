use std::collections::BTreeSet;

use nibiru_std::cw::{
    to_json_binary, Binary, Deps, DepsMut, Env, MessageInfo, Response, StdError,
};
use thiserror::Error;

use crate::address::{
    account_bytes, evm_bytes, normalize_member, validate_hook,
};
use crate::msg::{
    Action, ExecuteMsg, InstantiateMsg, QueryMsg, RoleMembers, Sudoers,
    SudoersResponse, ZeroGasActors, ZeroGasActorsResponse,
};
use crate::state::{
    ADAPTER, SUDOERS, WASM_BLOCK_HOOKS_CONTRACT, ZERO_GAS_ACTORS,
};

pub const CHAIN_PARAMS: &str = "chain_params";

#[derive(Debug, Error, PartialEq)]
pub enum ContractError {
    #[error(transparent)]
    Std(#[from] StdError),
    #[error("unauthorized")]
    Unauthorized,
    #[error("adapter must be a canonical 20-byte Nibiru module address")]
    InvalidAdapter,
    #[error("funds must be empty")]
    FundsNotAllowed,
    #[error("role must be nonempty without surrounding whitespace")]
    InvalidRole,
    #[error("duplicate role {0:?}")]
    DuplicateRole(String),
    #[error("member {0} cannot be added and removed together")]
    ConflictingRoleEdit(String),
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(
    deps: DepsMut,
    _env: Env,
    info: MessageInfo,
    msg: InstantiateMsg,
) -> Result<Response, ContractError> {
    require_no_funds(&info)?;
    let adapter_bytes = account_bytes(&msg.adapter)
        .map_err(|_| ContractError::InvalidAdapter)?;
    if adapter_bytes.len() != 20
        || msg.adapter != msg.adapter.to_ascii_lowercase()
    {
        return Err(ContractError::InvalidAdapter);
    }
    let mut state = msg.sudoers;
    account_bytes(&state.root)?;
    for entry in &mut state.roles {
        validate_role(&entry.role)?;
        entry.members = normalize_members(&entry.members)?.into_iter().collect();
    }
    state.roles.sort_by(|a, b| a.role.cmp(&b.role));
    if let Some(pair) = state
        .roles
        .windows(2)
        .find(|pair| pair[0].role == pair[1].role)
    {
        return Err(ContractError::DuplicateRole(pair[0].role.clone()));
    }
    let actors = msg.zero_gas_actors.unwrap_or_default();
    validate_actors(&actors)?;
    validate_hook(&msg.wasm_block_hooks_contract)?;

    ADAPTER.save(deps.storage, &msg.adapter)?;
    SUDOERS.save(deps.storage, &state)?;
    ZERO_GAS_ACTORS.save(deps.storage, &actors)?;
    WASM_BLOCK_HOOKS_CONTRACT
        .save(deps.storage, &msg.wasm_block_hooks_contract)?;
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn execute(
    deps: DepsMut,
    _env: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> Result<Response, ContractError> {
    require_no_funds(&info)?;
    // The app constructs a dedicated module account and forwards only after
    // protobuf validation and verification of the message's GetSigners.
    require(info.sender.as_str() == ADAPTER.load(deps.storage)?)?;
    let sender_bytes = account_bytes(&msg.sender)?;
    let mut state = SUDOERS.load(deps.storage)?;
    let action = match msg.action {
        Action::ChangeRoot { new_root } => {
            account_bytes(&new_root)?;
            // The native ChangeRoot handler compares the decoded account bytes.
            require(account_bytes(&state.root)? == sender_bytes)?;
            state.root = new_root;
            SUDOERS.save(deps.storage, &state)?;
            "change_root"
        }
        Action::UpdateRoleMembers { role, add, remove } => {
            require(has_permission(
                &state,
                &msg.sender.to_ascii_lowercase(),
                "",
            ))?;
            update_role_members(&mut state, role, &add, &remove)?;
            SUDOERS.save(deps.storage, &state)?;
            "update_role_members"
        }
        Action::EditZeroGasActors { mut actors } => {
            require(has_permission(
                &state,
                &msg.sender.to_ascii_lowercase(),
                CHAIN_PARAMS,
            ))?;
            validate_actors(&actors)?;
            dedup(&mut actors.senders);
            dedup(&mut actors.contracts);
            dedup(&mut actors.always_zero_gas_contracts);
            ZERO_GAS_ACTORS.save(deps.storage, &actors)?;
            "edit_zero_gas_actors"
        }
        Action::EditWasmBlockHooksContract { contract } => {
            // The native registry edit uses the original protobuf sender text.
            require(msg.sender == state.root)?;
            validate_hook(&contract)?;
            WASM_BLOCK_HOOKS_CONTRACT.save(deps.storage, &contract)?;
            "edit_wasm_block_hooks_contract"
        }
    };
    Ok(Response::new().add_attribute("action", action))
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn query(deps: Deps, _env: Env, msg: QueryMsg) -> Result<Binary, StdError> {
    match msg {
        QueryMsg::Sudoers {} => to_json_binary(&SudoersResponse {
            sudoers: SUDOERS.load(deps.storage)?,
        }),
        QueryMsg::ZeroGasActors {} => to_json_binary(&ZeroGasActorsResponse {
            actors: ZERO_GAS_ACTORS.load(deps.storage)?,
        }),
        QueryMsg::WasmBlockHooksContract {} => {
            to_json_binary(&WASM_BLOCK_HOOKS_CONTRACT.load(deps.storage)?)
        }
        QueryMsg::HasPermission { actor, role } => {
            account_bytes(&actor)?;
            let actor = actor.to_ascii_lowercase();
            to_json_binary(&has_permission(
                &SUDOERS.load(deps.storage)?,
                &actor,
                &role,
            ))
        }
    }
}

fn require_no_funds(info: &MessageInfo) -> Result<(), ContractError> {
    if !info.funds.is_empty() {
        return Err(ContractError::FundsNotAllowed);
    }
    Ok(())
}

fn require(allowed: bool) -> Result<(), ContractError> {
    if !allowed {
        return Err(ContractError::Unauthorized);
    }
    Ok(())
}

fn has_permission(state: &Sudoers, actor: &str, role: &str) -> bool {
    actor == state.root
        || (!role.is_empty()
            && state.roles.iter().any(|entry| {
                entry.role == role
                    && entry
                        .members
                        .binary_search_by(|member| member.as_str().cmp(actor))
                        .is_ok()
            }))
}

fn validate_role(role: &str) -> Result<(), ContractError> {
    if role.is_empty() || role.trim() != role {
        return Err(ContractError::InvalidRole);
    }
    Ok(())
}

fn normalize_members(members: &[String]) -> Result<BTreeSet<String>, StdError> {
    members
        .iter()
        .map(|input| normalize_member(input))
        .collect()
}

fn update_role_members(
    state: &mut Sudoers,
    role: String,
    add: &[String],
    remove: &[String],
) -> Result<(), ContractError> {
    validate_role(&role)?;
    let add = normalize_members(add)?;
    let remove = normalize_members(remove)?;
    if let Some(member) = add.intersection(&remove).next() {
        return Err(ContractError::ConflictingRoleEdit(member.clone()));
    }
    match state.roles.binary_search_by(|entry| entry.role.cmp(&role)) {
        Ok(index) => {
            let mut members = core::mem::take(&mut state.roles[index].members)
                .into_iter()
                .collect::<BTreeSet<_>>();
            members.extend(add);
            members.retain(|member| !remove.contains(member));
            if members.is_empty() {
                state.roles.remove(index);
            } else {
                state.roles[index].members = members.into_iter().collect();
            }
        }
        Err(index) if !add.is_empty() => state.roles.insert(
            index,
            RoleMembers {
                role,
                members: add.into_iter().collect(),
            },
        ),
        Err(_) => {}
    }
    Ok(())
}

fn validate_actors(actors: &ZeroGasActors) -> Result<(), StdError> {
    for sender in &actors.senders {
        account_bytes(sender)?;
    }
    for contract in &actors.contracts {
        if evm_bytes(contract).is_none() {
            account_bytes(contract)?;
        }
    }
    for contract in &actors.always_zero_gas_contracts {
        if evm_bytes(contract).is_none() {
            return Err(StdError::generic_err(format!(
                "invalid EVM address: {contract}"
            )));
        }
    }
    Ok(())
}

fn dedup(addresses: &mut Vec<String>) {
    let mut seen = BTreeSet::new();
    addresses.retain(|address| seen.insert(address.clone()));
}
