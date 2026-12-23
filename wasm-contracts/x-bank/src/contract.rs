use std::collections::BTreeMap;

use nibiru_std::cw::{
    DenomMetadata, DepsMut, Env, MessageInfo, Response, Storage,
    Uint256,
};
use nibiru_std::proto::cosmos::bank::v1beta1::{
    DenomUnit as ProtoUnit, Metadata as ProtoMetadata,
};
use prost::Message;

use crate::error::{ContractError, Result};
use crate::ledger::{check_coins, signed, Ledger};
use crate::msg::{
    Coin, ExecuteMsg, Genesis, InstantiateMsg, MigrateMsg, NamedMinter, SudoMsg,
};
use crate::state::{
    self, Account, Minter, Policy, FEE_COLLECTOR, NET_WEI, NIBI, POLICY,
    WEI_PER_UNIBI,
};

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(
    deps: DepsMut,
    _: Env,
    info: MessageInfo,
    msg: InstantiateMsg,
) -> Result<Response> {
    reject_funds(&info)?;
    let store = deps.storage;
    let Policy {
        authority,
        send_enabled,
        blocked,
        ..
    } = &msg.policy;
    Account::parse(authority)?;
    for denom in send_enabled.keys() {
        state::check_denom(denom)?;
    }
    for address in blocked {
        // Blocked accounts are looked up by their canonical text.
        if Account::parse(address)?.as_str() != address {
            return Err(ContractError::InvalidAddress(address.clone()));
        }
    }
    POLICY.save(store, &msg.policy)?;
    for NamedMinter { name, minter } in &msg.minters {
        state::set_minter(store, name, Some(minter))?;
    }
    import(store, msg.genesis)?;
    Ok(Response::new())
}

/// Go `InitGenesis`, and also accepts the state of a chain whose EVM has
/// split unibi into wei.
fn import(store: &mut dyn Storage, genesis: Genesis) -> Result<()> {
    let invalid = |what: &str| ContractError::InvalidGenesis(what.to_string());
    let mut sums = BTreeMap::<String, Uint256>::new();
    for balance in genesis.balances {
        let account = Account::parse(&balance.address)?;
        check_coins(&balance.coins)?;
        for Coin { denom, amount } in balance.coins {
            let old = state::balance(store, &account, &denom)?;
            if !old.is_zero() {
                return Err(invalid("duplicate balance"));
            }
            state::set_balance(store, &account, &denom, old, amount);
            let total = sums.entry(denom).or_default();
            *total = total.checked_add(amount)?;
        }
    }
    let sums: Vec<_> = sums
        .into_iter()
        .map(|(denom, amount)| Coin { denom, amount })
        .collect();
    // The EVM splits unibi into wei, so whole unibi need not add up to supply.
    let others = |coins: &[Coin]| -> Vec<_> {
        coins.iter().filter(|c| c.denom != NIBI).cloned().collect()
    };
    check_coins(&genesis.supply)?;
    let given = if genesis.supply.is_empty() {
        &sums
    } else {
        &genesis.supply
    };
    if others(given) != others(&sums) {
        return Err(invalid("supply differs from the sum of balances"));
    }
    for Coin { denom, amount } in given {
        state::set_supply(store, denom, *amount);
    }
    for metadata in genesis.metadata {
        set_metadata(store, metadata)?;
    }
    let mut wei = Uint256::zero();
    for remainder in genesis.wei {
        let account = Account::parse(&remainder.address)?;
        if remainder.wei >= Uint256::from(WEI_PER_UNIBI) {
            return Err(invalid("wei remainder of one unibi or more"));
        }
        if !state::wei(store, &account)?.is_zero() {
            return Err(invalid("duplicate wei remainder"));
        }
        state::set_wei(store, &account, remainder.wei);
        wei = wei.checked_add(remainder.wei)?;
    }
    let in_wei = |coins: &[Coin]| {
        let nibi = coins.iter().find(|coin| coin.denom == NIBI);
        nibi.map_or(Uint256::zero(), |coin| coin.amount)
            .checked_mul(WEI_PER_UNIBI.into())
    };
    let held = in_wei(&sums)?.checked_add(wei)?;
    let net = signed(held)?.checked_sub(signed(in_wei(given)?)?)?;
    if !net.is_zero() {
        NET_WEI.save(store, &net)?;
    }
    Ok(())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn sudo(deps: DepsMut, _: Env, msg: SudoMsg) -> Result<Response> {
    let mut ledger = Ledger::new(deps.storage);
    match msg {
        SudoMsg::AttachFunds { amount, .. } | SudoMsg::PayFee { amount, .. }
            if amount.is_empty() => {}
        SudoMsg::Send {
            from,
            to,
            amount,
        } => {
            let from = Account::parse(&from)?;
            let to = Account::parse(&to)?;
            require_coins(&amount)?;
            let policy = POLICY.load(ledger.store)?;
            policy.check_enabled(&amount)?;
            policy.check_recipient(&to)?;
            ledger.transfer(&from, &to, &amount)?;
        }
        SudoMsg::MultiSend {
            from,
            outputs,
        } => {
            let from = Account::parse(&from)?;
            if outputs.is_empty() {
                return Err(ContractError::InvalidCoins(String::new()));
            }
            let policy = POLICY.load(ledger.store)?;
            let outputs = outputs
                .into_iter()
                .map(|output| {
                    let to = Account::parse(&output.to)?;
                    require_coins(&output.amount)?;
                    policy.check_enabled(&output.amount)?;
                    policy.check_recipient(&to)?;
                    Ok((to, output))
                })
                .collect::<Result<Vec<_>>>()?;
            ledger.multi_send(&from, &outputs)?;
        }
        SudoMsg::AttachFunds {
            from,
            contract,
            amount,
        } => {
            let from = Account::parse(&from)?;
            let contract = Account::parse(&contract)?;
            let policy = POLICY.load(ledger.store)?;
            policy.check_enabled(&amount)?;
            policy.check_recipient(&contract)?;
            ledger.transfer(&from, &contract, &amount)?;
            ledger.events.retain(|event| event.ty != "message");
        }
        SudoMsg::PayFee {
            payer,
            amount,
        } => {
            let payer = Account::parse(&payer)?;
            let collector = Account::parse(FEE_COLLECTOR)?;
            ledger.transfer(&payer, &collector, &amount)?;
        }
        SudoMsg::Transfer {
            from,
            to,
            amount,
        } => {
            let from = Account::parse(&from)?;
            let to = Account::parse(&to)?;
            ledger.transfer(&from, &to, &amount)?;
        }
        SudoMsg::PayOut { from, to, amount } => {
            let from = Account::parse(&from)?;
            let to = Account::parse(&to)?;
            POLICY.load(ledger.store)?.check_recipient(&to)?;
            ledger.transfer(&from, &to, &amount)?;
        }
        SudoMsg::Delegate {
            delegator,
            pool,
            amount,
        } => ledger.delegate(
            &Account::parse(&delegator)?,
            &Account::parse(&pool)?,
            &amount,
        )?,
        SudoMsg::Undelegate {
            pool,
            delegator,
            amount,
        } => ledger.undelegate(
            &Account::parse(&pool)?,
            &Account::parse(&delegator)?,
            &amount,
        )?,
        SudoMsg::Mint { minter, amount, to } => {
            mint(&mut ledger, None, &minter, &amount, to)?
        }
        SudoMsg::Burn {
            minter,
            amount,
            from,
        } => {
            let from = from.map(|from| Account::parse(&from)).transpose()?;
            let minter =
                authorize(&ledger, None, &minter, &amount, |m| m.burn)?;
            ledger.burn(&minter, &amount, from.as_ref())?;
        }
        SudoMsg::ChangeWei { changes } => ledger.change_wei(&changes)?,
        SudoMsg::SetMetadata { metadata } => {
            set_metadata(ledger.store, metadata)?
        }
        SudoMsg::SetMinter { name, minter } => {
            state::set_minter(ledger.store, &name, minter.as_ref())?
        }
        SudoMsg::SetBlocked { address, blocked } => {
            let address = Account::parse(&address)?.as_str().to_string();
            let mut policy = POLICY.load(ledger.store)?;
            if blocked {
                policy.blocked.insert(address);
            } else {
                policy.blocked.remove(&address);
            }
            POLICY.save(ledger.store, &policy)?;
        }
    }
    Ok(Response::new().add_events(ledger.events))
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn execute(
    deps: DepsMut,
    _: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> Result<Response> {
    reject_funds(&info)?;
    let sender = info.sender.as_str();
    let mut ledger = Ledger::new(deps.storage);
    match msg {
        ExecuteMsg::Mint { minter, amount, to } => {
            mint(&mut ledger, Some(sender), &minter, &amount, to)?
        }
        ExecuteMsg::Burn { minter, amount } => {
            let minter =
                authorize(&ledger, Some(sender), &minter, &amount, |m| m.burn)?;
            ledger.burn(&minter, &amount, None)?;
        }
        ExecuteMsg::SetMetadata { minter, metadata } => {
            let base = Coin {
                denom: metadata.base.clone(),
                amount: Uint256::zero(),
            };
            authorize(&ledger, Some(sender), &minter, &[base], |m| m.mint)?;
            set_metadata(ledger.store, metadata)?;
        }
        ExecuteMsg::SetDefaultSendEnabled { enabled } => {
            let mut policy = authority_policy(ledger.store, sender)?;
            policy.default_send_enabled = enabled;
            POLICY.save(ledger.store, &policy)?;
        }
        ExecuteMsg::SetSendEnabled {
            send_enabled,
            use_default_for,
        } => {
            let mut policy = authority_policy(ledger.store, sender)?;
            for entry in send_enabled {
                state::check_denom(&entry.denom)?;
                policy.send_enabled.insert(entry.denom, entry.enabled);
            }
            for denom in use_default_for {
                policy.send_enabled.remove(&denom);
            }
            POLICY.save(ledger.store, &policy)?;
        }
    }
    Ok(Response::new().add_events(ledger.events))
}

/// Accepts new code over the same records.
#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn migrate(_: DepsMut, _: Env, _: MigrateMsg) -> Result<Response> {
    Ok(Response::new())
}

fn reject_funds(info: &MessageInfo) -> Result<()> {
    if info.funds.is_empty() {
        return Ok(());
    }
    Err(ContractError::Unauthorized(
        "the bank contract does not accept funds".to_string(),
    ))
}

/// User sends must name at least one coin. Protocol transfers may be empty.
fn require_coins(coins: &[Coin]) -> Result<()> {
    if coins.is_empty() {
        return Err(ContractError::InvalidCoins(String::new()));
    }
    Ok(())
}

fn authority_policy(store: &dyn Storage, sender: &str) -> Result<Policy> {
    let policy = POLICY.load(store)?;
    if sender != policy.authority {
        return Err(ContractError::Unauthorized(format!(
            "{sender} is not the bank authority"
        )));
    }
    Ok(policy)
}

/// Loads a named minter that has the permission for every coin. A calling
/// contract must also be the minter's own account.
fn authorize(
    ledger: &Ledger,
    sender: Option<&str>,
    name: &str,
    coins: &[Coin],
    allowed: impl Fn(&Minter) -> bool,
) -> Result<Minter> {
    let minter = state::minter(ledger.store, name)?.filter(|minter| {
        allowed(minter)
            && sender.map_or(true, |sender| sender == minter.account)
            && coins.iter().all(|coin| minter.covers(&coin.denom))
    });
    minter.ok_or_else(|| ContractError::Unauthorized(format!("minter {name}")))
}

fn mint(
    ledger: &mut Ledger,
    sender: Option<&str>,
    name: &str,
    amount: &[Coin],
    to: Option<String>,
) -> Result<()> {
    let to = to.map(|to| Account::parse(&to)).transpose()?;
    let minter = authorize(ledger, sender, name, amount, |m| m.mint)?;
    if let Some(to) = &to {
        POLICY.load(ledger.store)?.check_recipient(to)?;
    }
    ledger.mint(&minter, amount, to.as_ref())
}

/// Stores metadata as the Go keeper does. Whoever creates the metadata
/// validates its text.
fn set_metadata(
    store: &mut dyn Storage,
    metadata: DenomMetadata,
) -> Result<()> {
    state::check_denom(&metadata.base)?;
    let record = ProtoMetadata {
        description: metadata.description,
        denom_units: metadata
            .denom_units
            .into_iter()
            .map(|unit| ProtoUnit {
                denom: unit.denom,
                exponent: unit.exponent,
                aliases: unit.aliases,
            })
            .collect(),
        base: metadata.base,
        display: metadata.display,
        name: metadata.name,
        symbol: metadata.symbol,
        uri: metadata.uri,
        uri_hash: metadata.uri_hash,
    };
    store.set(&state::metadata_key(&record.base), &record.encode_to_vec());
    Ok(())
}
