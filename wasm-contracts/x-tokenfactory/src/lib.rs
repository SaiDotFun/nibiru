pub mod msg;

use msg::{
    DenomRecord, DenomUnit, ExecuteMsg, HostMsg, InstantiateMsg, Metadata,
    Params, QueryMsg,
};
use nibiru_std::cw::{
    to_json_binary, Addr, Binary, Deps, DepsMut, Env, MessageInfo, Order,
    Response, StdError, StdResult, Storage, Uint256,
};
use nibiru_std::cw_state::{Bound, Item, Map};
use nibiru_std::ext_raw::{ExtKey, Module};
use nibiru_std::proto::nibiru::sudo::{
    QuerySudoersRequest, QuerySudoersResponse,
};
use nibiru_std::proto::NibiruStargateQuery;
use thiserror::Error;

// These keys and JSON values are the raw read interface for host callers.
const AUTHORITY: Item<String> = Item::new("authority");
const PARAMS: Item<Params> = Item::new("params");
/// Full denom to admin. The denom itself records the creator.
const ADMINS: Map<&str, String> = Map::new("admins");

const ROLE_TF_OPER: &str = "tf_oper";
const BANK_METADATA_PREFIX: &[u8] = &[0x01];

#[derive(Debug, Error, PartialEq)]
pub enum ContractError {
    #[error(transparent)]
    Std(#[from] StdError),
    #[error("tokenfactory does not accept funds")]
    FundsNotAllowed,
    #[error("denom format error: expected \"tf/{{creator-bech32}}/{{subdenom}}\", got {0}")]
    InvalidDenom(String),
    #[error("duplicate denom: {0}")]
    DuplicateDenom(String),
    #[error("attempting to create denom that is already registered (has bank metadata): {0}")]
    AlreadyRegistered(String),
    #[error("denom not found: {0}")]
    DenomNotFound(String),
    #[error("cannot set gas creation cost to zero")]
    InvalidParams,
    #[error("amount must be positive")]
    ZeroAmount,
    #[error("invalid signing authority, expected {authority} or x/sudo root/tf_oper member. Sender was {sender}")]
    CannotCreate { authority: String, sender: String },
    #[error("invalid authority; expected {authority}, got {sender}")]
    NotAuthority { authority: String, sender: String },
    #[error("unauthorized: missing sudo permissions: {0}")]
    NotSudo(String),
    #[error("only the current admin can set a new admin: current admin ({admin}), sender ({sender})")]
    CannotChangeAdmin { admin: String, sender: String },
    #[error("sender must be admin: sender ({sender}), admin ({admin})")]
    NotAdmin { admin: String, sender: String },
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(
    deps: DepsMut,
    _: Env,
    info: MessageInfo,
    msg: InstantiateMsg,
) -> Result<Response, ContractError> {
    reject_funds(&info)?;
    deps.api.addr_validate(&msg.authority)?;
    validate_params(&msg.params)?;
    AUTHORITY.save(deps.storage, &msg.authority)?;
    PARAMS.save(deps.storage, &msg.params)?;
    for DenomRecord { denom, admin } in msg.denoms {
        validate_denom(&denom)?;
        if ADMINS.has(deps.storage, &denom) {
            return Err(ContractError::DuplicateDenom(denom));
        }
        ADMINS.save(deps.storage, &denom, &admin)?;
    }
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn execute(
    deps: DepsMut,
    _: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> Result<Response<HostMsg>, ContractError> {
    reject_funds(&info)?;
    let sender = info.sender.into_string();
    let response = Response::new();
    Ok(match msg {
        ExecuteMsg::CreateDenom { subdenom } => {
            let authority = AUTHORITY.load(deps.storage)?;
            if sender != authority && !is_tf_oper(deps.as_ref(), &sender)? {
                return Err(ContractError::CannotCreate { authority, sender });
            }
            let denom = format!("tf/{sender}/{subdenom}");
            validate_denom(&denom)?;
            // Any bank metadata claims the denom, whoever wrote it.
            if ADMINS.has(deps.storage, &denom)
                || has_bank_metadata(deps.as_ref(), &denom)?
            {
                return Err(ContractError::AlreadyRegistered(denom));
            }
            ADMINS.save(deps.storage, &denom, &sender)?;
            response
                .add_message(HostMsg::SetDenomMetadata {
                    metadata: default_metadata(&denom),
                })
                .add_attribute("action", "create_denom")
                .add_attribute("creator", sender)
                .add_attribute("new_token_denom", denom)
        }
        ExecuteMsg::ChangeAdmin { denom, new_admin } => {
            let admin = load_admin(deps.storage, &denom)?;
            if !admin.eq_ignore_ascii_case(&sender) {
                return Err(ContractError::CannotChangeAdmin { admin, sender });
            }
            let new_admin = validate_address(deps.as_ref(), &new_admin)?;
            ADMINS.save(deps.storage, &denom, &new_admin.to_string())?;
            response
                .add_attribute("action", "change_admin")
                .add_attribute("denom", denom)
                .add_attribute("old_admin", sender)
                .add_attribute("new_admin", new_admin)
        }
        ExecuteMsg::UpdateParams { params } => {
            let authority = AUTHORITY.load(deps.storage)?;
            if sender != authority {
                return Err(ContractError::NotAuthority { authority, sender });
            }
            validate_params(&params)?;
            PARAMS.save(deps.storage, &params)?;
            response.add_attribute("action", "update_params")
        }
        ExecuteMsg::Mint {
            denom,
            amount,
            mint_to,
        } => {
            require_positive(amount)?;
            require_admin(deps.storage, &denom, &sender)?;
            let to = or_sender(deps.as_ref(), mint_to, &sender)?;
            response
                .add_attribute("action", "mint")
                .add_attribute("denom", &denom)
                .add_attribute("amount", amount)
                .add_attribute("to", &to)
                .add_message(HostMsg::Mint { denom, amount, to })
        }
        ExecuteMsg::Burn {
            denom,
            amount,
            burn_from,
        } => {
            require_positive(amount)?;
            require_admin(deps.storage, &denom, &sender)?;
            let from = or_sender(deps.as_ref(), burn_from, &sender)?;
            burn(response, "burn", denom, amount, from)
        }
        ExecuteMsg::BurnNative { denom, amount } => {
            require_positive(amount)?;
            burn(response, "burn_native", denom, amount, sender)
        }
        ExecuteMsg::SetDenomMetadata { metadata } => {
            require_admin(deps.storage, &metadata.base, &sender)?;
            set_metadata(response, "set_denom_metadata", metadata)
        }
        ExecuteMsg::SudoSetDenomMetadata { metadata } => {
            if !is_tf_oper(deps.as_ref(), &sender)? {
                return Err(ContractError::NotSudo(sender));
            }
            set_metadata(response, "sudo_set_denom_metadata", metadata)
        }
    })
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn query(
    deps: Deps,
    _: Env,
    msg: QueryMsg,
) -> Result<Binary, ContractError> {
    Ok(match msg {
        QueryMsg::Params {} => to_json_binary(&PARAMS.load(deps.storage)?)?,
        QueryMsg::Denoms { creator } => {
            // '0' follows '/', so this range covers exactly "tf/{creator}/*".
            let (start, end) =
                (format!("tf/{creator}/"), format!("tf/{creator}0"));
            let denoms = ADMINS
                .keys(
                    deps.storage,
                    Some(Bound::inclusive(start.as_str())),
                    Some(Bound::exclusive(end.as_str())),
                    Order::Ascending,
                )
                .collect::<StdResult<Vec<String>>>()?;
            to_json_binary(&denoms)?
        }
        QueryMsg::Denom { denom } => {
            let admin = load_admin(deps.storage, &denom)?;
            to_json_binary(&DenomRecord { denom, admin })?
        }
    })
}

fn burn(
    response: Response<HostMsg>,
    action: &str,
    denom: String,
    amount: Uint256,
    from: String,
) -> Response<HostMsg> {
    response
        .add_attribute("action", action)
        .add_attribute("denom", &denom)
        .add_attribute("amount", amount)
        .add_attribute("from", &from)
        .add_message(HostMsg::Burn {
            denom,
            amount,
            from,
        })
}

fn set_metadata(
    response: Response<HostMsg>,
    action: &str,
    metadata: Metadata,
) -> Response<HostMsg> {
    response
        .add_attribute("action", action)
        .add_attribute("denom", &metadata.base)
        .add_message(HostMsg::SetDenomMetadata { metadata })
}

fn reject_funds(info: &MessageInfo) -> Result<(), ContractError> {
    if !info.funds.is_empty() {
        return Err(ContractError::FundsNotAllowed);
    }
    Ok(())
}

fn require_positive(amount: Uint256) -> Result<(), ContractError> {
    if amount.is_zero() {
        return Err(ContractError::ZeroAmount);
    }
    Ok(())
}

fn validate_params(params: &Params) -> Result<(), ContractError> {
    if params.denom_creation_gas_consume.is_zero() {
        return Err(ContractError::InvalidParams);
    }
    Ok(())
}

fn validate_denom(denom: &str) -> Result<(), ContractError> {
    match denom.split('/').collect::<Vec<_>>()[..] {
        ["tf", creator, subdenom]
            if !creator.is_empty() && !subdenom.is_empty() =>
        {
            Ok(())
        }
        _ => Err(ContractError::InvalidDenom(denom.to_owned())),
    }
}

/// Bech32 also permits all-uppercase text. Store the canonical lowercase form.
fn validate_address(deps: Deps, address: &str) -> StdResult<Addr> {
    if address.bytes().any(|b| b.is_ascii_lowercase()) {
        return deps.api.addr_validate(address);
    }
    deps.api.addr_validate(&address.to_ascii_lowercase())
}

fn or_sender(
    deps: Deps,
    address: Option<String>,
    sender: &str,
) -> StdResult<String> {
    match address {
        Some(address) => Ok(validate_address(deps, &address)?.into_string()),
        None => Ok(sender.to_owned()),
    }
}

fn load_admin(
    storage: &dyn Storage,
    denom: &str,
) -> Result<String, ContractError> {
    ADMINS
        .may_load(storage, denom)?
        .ok_or_else(|| ContractError::DenomNotFound(denom.to_owned()))
}

/// Imported admins keep their original text, which can be uppercase bech32.
fn require_admin(
    storage: &dyn Storage,
    denom: &str,
    sender: &str,
) -> Result<(), ContractError> {
    let admin = load_admin(storage, denom)?;
    if !admin.eq_ignore_ascii_case(sender) {
        return Err(ContractError::NotAdmin {
            admin,
            sender: sender.to_owned(),
        });
    }
    Ok(())
}

fn is_tf_oper(deps: Deps, sender: &str) -> StdResult<bool> {
    let request = QuerySudoersRequest {}
        .into_stargate_query()
        .map_err(|err| StdError::generic_err(err.to_string()))?;
    let response: QuerySudoersResponse = deps.querier.query(&request)?;
    let sudoers = response.sudoers.unwrap_or_default();
    Ok(sender == sudoers.root
        || sudoers.roles.iter().any(|entry| {
            entry.role == ROLE_TF_OPER
                && entry.members.iter().any(|member| member == sender)
        }))
}

fn has_bank_metadata(deps: Deps, denom: &str) -> StdResult<bool> {
    let key = [BANK_METADATA_PREFIX, denom.as_bytes()].concat();
    let record = deps
        .querier
        .query_ext_raw(ExtKey::new(Module::Bank, &key))?;
    Ok(record.is_some())
}

fn default_metadata(denom: &str) -> Metadata {
    Metadata {
        denom_units: vec![DenomUnit {
            denom: denom.to_owned(),
            ..Default::default()
        }],
        base: denom.to_owned(),
        // Bank validation requires the remaining names.
        display: denom.to_owned(),
        name: denom.to_owned(),
        symbol: denom.to_owned(),
        ..Default::default()
    }
}

#[cfg(test)]
mod tests;
