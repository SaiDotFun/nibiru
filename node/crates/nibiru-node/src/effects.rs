//! Native operations of contracts with a role, outside block callbacks.

use nibiru_node_fees::{
    check_recipient, module_address, parse_bech32_address, validate_coins,
    validate_denom, Account, Accounts, Bank, Coin, GasKv, NativeBank,
    DENOM_UNIBI, U256,
};
use nibiru_node_store::store_key;
use nibiru_node_types::{Event, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{
    self as wasm, encode_address, keys, sdk, wasm::UNKNOWN_MSG, Code, Ctx,
    WasmHost,
};
use prost::Message;
use serde::Deserialize;
use serde_json::{json, value::RawValue, Value};

use crate::block::STAKING;
use crate::messages::read_module_account;
use crate::mint::event;
use crate::steps::{distribution_events, slashing_events, sudo_text};

const UNKNOWN_ADDRESS: Code = Code {
    codespace: "sdk",
    code: 9,
    text: "unknown address",
};
const BONDED: &str = "bonded_tokens_pool";
const NOT_BONDED: &str = "not_bonded_tokens_pool";

/// The part of `cosmwasm.wasm.v1.XGrant` that this node applies.
#[derive(Clone, PartialEq, Message)]
struct Grant {
    #[prost(string, tag = "1")]
    module: String,
    #[prost(bool, tag = "4")]
    send_from_module: bool,
}

#[derive(Deserialize)]
struct EffectCoin {
    denom: String,
    amount: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum GrantMessage {
    SendFromModule { to: String, amount: Vec<EffectCoin> },
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct StakingMessage {
    staking: Vec<Effect>,
}

#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum Effect {
    DelegateCoins {
        delegator: String,
        pool: String,
        amount: EffectCoin,
    },
    UndelegateCoins {
        delegator: String,
        amount: EffectCoin,
    },
    MovePool {
        to: String,
        amount: EffectCoin,
    },
    Burn {
        pool: String,
        amount: EffectCoin,
    },
    Hook(Box<RawValue>),
    Event {
        r#type: String,
        attributes: Vec<(String, String)>,
    },
}

impl EffectCoin {
    fn parse(&self) -> wasm::Result<Coin> {
        let Self { denom, amount } = self;
        let invalid = || sdk::INVALID_COINS.wrap(format!("{amount}{denom}"));
        let amount = U256::from_str_radix(amount, 10).map_err(|_| invalid())?;
        validate_denom(denom).map_err(|_| invalid())?;
        Ok(Coin::new(denom.clone(), amount))
    }

    /// Go drops a zero amount, and then still records the empty transfer.
    fn coins(&self) -> wasm::Result<Vec<Coin>> {
        let coin = self.parse()?;
        Ok(if coin.amount.is_zero() {
            vec![]
        } else {
            vec![coin]
        })
    }
}

/// Applies one custom message of the contract registered for `role`.
// The arguments of `Chain::role_effect`, which calls this.
#[allow(clippy::too_many_arguments)]
pub(crate) fn apply_role_effect(
    host: &WasmHost,
    ctx: &Ctx,
    signer: Option<&[u8]>,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    events: &mut Vec<Event>,
    role: &str,
    msg: &RawValue,
) -> wasm::Result<()> {
    if role != STAKING {
        return apply_grant(store, gas, events, role, msg);
    }
    let msg: StakingMessage = serde_json::from_str(msg.get()).map_err(|e| {
        sdk::INVALID_REQUEST.wrap(format!("x-staking effects: {e}"))
    })?;
    for step in batch_hooks(&msg.staking) {
        match step {
            Step::Hooks(hooks) => {
                run_hooks(host, ctx, store, gas, events, &hooks)?
            }
            Step::Other(effect) => {
                apply_effect(signer, store, gas, events, effect)?
            }
        }
    }
    Ok(())
}

/// Hooks that run together, or one other effect.
enum Step<'a> {
    Hooks(Vec<&'a RawValue>),
    Other(&'a Effect),
}

/// Groups hooks like Go's `batchHooks`. A hook that pays rewards runs in its
/// own place, because it emits events. The others emit none and carry their
/// own staking values, so they join the hooks before them.
fn batch_hooks(effects: &[Effect]) -> Vec<Step<'_>> {
    let mut steps: Vec<Step> = vec![];
    for effect in effects {
        let Effect::Hook(hook) = effect else {
            steps.push(Step::Other(effect));
            continue;
        };
        let count = if pays_rewards(hook) { 1 } else { steps.len() };
        let batch = steps.iter_mut().rev().take(count).find_map(|s| match s {
            Step::Hooks(hooks) => Some(hooks),
            Step::Other(_) => None,
        });
        match batch {
            Some(hooks) => hooks.push(hook),
            None => steps.push(Step::Hooks(vec![hook])),
        }
    }
    steps
}

fn pays_rewards(hook: &RawValue) -> bool {
    // A hook that does not parse keeps its place, and its receiver reports it.
    serde_json::from_str::<Value>(hook.get()).map_or(true, |hook| {
        !hook["before_delegation_shares_modified"].is_null()
            || !hook["after_validator_removed"].is_null()
    })
}

fn grant_key(role: &str) -> Vec<u8> {
    store_key("wasm", &[&[0x13], role.as_bytes()].concat())
}

fn apply_grant(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    events: &mut Vec<Event>,
    role: &str,
    msg: &RawValue,
) -> wasm::Result<()> {
    // Go reads the grant without gas.
    let grant = store.get(&grant_key(role))?.unwrap_or_default();
    let grant = Grant::decode(&grant[..]).map_err(|e| {
        wasm::Error::Store(format!("corrupt grant of {role}: {e}"))
    })?;
    let msg: GrantMessage = serde_json::from_str(msg.get())
        .map_err(|e| UNKNOWN_MSG.wrap(e.to_string()))?;
    let GrantMessage::SendFromModule { to, amount } = msg;
    if !grant.send_from_module {
        return Err(sdk::UNAUTHORIZED.wrap(format!(
            "X contract: {role} may not spend its module account"
        )));
    }
    let address = parse_bech32_address(&to)?;
    let mut coins = amount
        .iter()
        .map(EffectCoin::parse)
        .collect::<wasm::Result<Vec<_>>>()?;
    coins.sort_by(|a, b| a.denom.cmp(&b.denom));
    if coins.is_empty() {
        return Err(sdk::INVALID_COINS.wrap("empty amount"));
    }
    validate_coins(&coins).map_err(|e| sdk::INVALID_COINS.wrap(e))?;
    check_recipient(&address, &to)?;
    let from = module_address(&grant.module);
    let bank = &mut GasKv::new(store, gas);
    events.extend(NativeBank.send(bank, &from, &address, &coins)?);
    Ok(())
}

/// Passes the staking contract's hooks on: all of them to distribution, then
/// the ones that slashing acts on.
fn run_hooks(
    host: &WasmHost,
    ctx: &Ctx,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    events: &mut Vec<Event>,
    hooks: &[&RawValue],
) -> wasm::Result<()> {
    if hooks.is_empty() {
        return Ok(());
    }
    let mut call = |role: &str, msg: &str| {
        let key = keys::x_contract(role);
        let contract = store.get(&key)?;
        let contract = contract.ok_or_else(|| {
            wasm::Error::undefined(format!("no contract registered for {role}"))
        })?;
        let (_, events) = sudo_text(host, store, ctx, &contract, gas, msg)?;
        Ok::<_, wasm::Error>((encode_address(&contract), events))
    };
    // shortcut: the recorded contracts take one hook in each call. Send
    // `{"hooks":{"hooks":[..]}}` once a trace has contracts that know it.
    for hook in hooks {
        // Go passes the text on: the order of its keys costs gas.
        let msg = format!(r#"{{"hook":{}}}"#, hook.get());
        events.extend(distribution_events(call("x/distribution", &msg)?.1));
    }
    for hook in hooks {
        let hook: Value = serde_json::from_str(hook.get())
            .map_err(|e| sdk::INVALID_REQUEST.wrap(e.to_string()))?;
        if !hook["after_validator_bonded"].is_null() {
            let msg = json!({ "hook": hook }).to_string();
            let (contract, own) = call("x/slashing", &msg)?;
            events.extend(slashing_events(&contract, own));
        }
    }
    Ok(())
}

/// Runs every effect except hooks.
fn apply_effect(
    signer: Option<&[u8]>,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    events: &mut Vec<Event>,
    effect: &Effect,
) -> wasm::Result<()> {
    let bank = &mut GasKv::new(store, gas);
    match effect {
        Effect::DelegateCoins {
            delegator,
            pool,
            amount,
        } => {
            other_pool(pool)?;
            let from = parse_bech32_address(delegator)?;
            let coins = amount.coins()?;
            // The contract may only take coins from the account that signed.
            if signer != Some(&from[..]) {
                return Err(sdk::UNAUTHORIZED
                    .wrap(format!("{delegator} did not sign this delegation")));
            }
            let (to, account) = pool_account(bank, pool)?;
            for coin in &coins {
                // Moving the coins pays for this read.
                let balance = NativeBank.balance(&*store, &from, &coin.denom)?;
                if balance < coin.amount {
                    let balance = Coin::new(coin.denom.clone(), balance);
                    return Err(sdk::INSUFFICIENT_FUNDS.wrap(format!(
                        "failed to delegate; {balance} is smaller than {coin}"
                    )));
                }
            }
            let bank = &mut GasKv::new(store, gas);
            let [spent, received] = move_coins(bank, &from, &to, &coins)?;
            let wei = wei_change("bank.DelegateCoins", &account, &from);
            events.extend([spent, wei, received]);
        }
        Effect::UndelegateCoins { delegator, amount } => {
            let to = parse_bech32_address(delegator)?;
            let coins = amount.coins()?;
            let (from, account) = pool_account(bank, NOT_BONDED)?;
            if Accounts::get(bank, &to)?.is_none() {
                return Err(UNKNOWN_ADDRESS.wrap(format!(
                    "failed to track undelegation: account {delegator} does not exist"
                )));
            }
            events.extend(move_coins(bank, &from, &to, &coins)?);
            if coins.iter().any(|coin| coin.denom == DENOM_UNIBI) {
                events.push(wei_change("bank.UndelegateCoins", &account, &to));
            }
        }
        Effect::MovePool { to, amount } => {
            let from = module_address(other_pool(to)?);
            let coins = amount.coins()?;
            let to = read_module_account(bank, to)?;
            events.extend(NativeBank.send(bank, &from, &to, &coins)?);
        }
        Effect::Burn { pool, amount } => {
            other_pool(pool)?;
            let coins = amount.coins()?;
            let from = read_module_account(bank, pool)?;
            events.extend(NativeBank.burn(bank, &from, &coins)?);
        }
        Effect::Hook(_) => {}
        Effect::Event { r#type, attributes } => events.push(Event {
            kind: r#type.clone(),
            attributes: attributes.clone(),
        }),
    }
    Ok(())
}

fn other_pool(pool: &str) -> wasm::Result<&'static str> {
    match pool {
        BONDED => Ok(NOT_BONDED),
        NOT_BONDED => Ok(BONDED),
        _ => {
            Err(sdk::UNAUTHORIZED
                .wrap(format!("{pool:?} is not a staking pool")))
        }
    }
}

/// The address of a pool, and the text that Go prints for its account.
fn pool_account(
    store: &dyn KvRead,
    pool: &str,
) -> wasm::Result<([u8; 20], String)> {
    // Go reads the account twice when it delegates or undelegates.
    let address = read_module_account(store, pool)?;
    let Some(Account::Module(account)) = Accounts::get(store, &address)? else {
        return Err(wasm::Error::Store(format!("{pool} is no module account")));
    };
    let base = account.base_account.unwrap_or_default();
    let mut text = format!(
        "base_account:<address:{:?} account_number:{} > name:{:?} ",
        base.address, base.account_number, account.name
    );
    for permission in account.permissions {
        text += &format!("permissions:{permission:?} ");
    }
    Ok((address, text))
}

/// Moves coins without looking the recipient up: Go does not either when it
/// delegates or undelegates, and the read would cost gas.
fn move_coins(
    store: &mut dyn KvWrite,
    from: &[u8],
    to: &[u8],
    coins: &[Coin],
) -> wasm::Result<[Event; 2]> {
    Ok([
        NativeBank.sub_coins(store, from, coins)?,
        NativeBank.add_coins(store, to, coins)?,
    ])
}

fn wei_change(reason: &str, pool: &str, delegator: &[u8]) -> Event {
    let addresses = format!("{pool}, {}", encode_address(delegator));
    event(
        "wei_change",
        &[
            ("wei_change_reason", reason.into()),
            ("wei_change_addrs", addresses),
        ],
    )
}

#[cfg(test)]
mod tests {
    use nibiru_node_fees::TxGas;
    use nibiru_node_types::MemStore;
    use nibiru_std::proto::cosmos::auth::v1beta1::ModuleAccount;

    use super::*;

    const ALICE: [u8; 20] = [1; 20];

    fn effect(json: Value) -> Effect {
        // From text, because a hook keeps its text.
        serde_json::from_str(&json.to_string()).unwrap()
    }

    #[test]
    fn hooks_that_pay_rewards_keep_their_place() {
        let batches = |names: &[&str]| {
            let effects: Vec<_> = names
                .iter()
                .map(|name| match *name {
                    "move" => json!({ "move_pool": { "to": BONDED,
                        "amount": { "denom": DENOM_UNIBI, "amount": "1" } } }),
                    hook => json!({ "hook": { hook: {} } }),
                })
                .map(effect)
                .collect();
            let steps = batch_hooks(&effects);
            let sizes = steps.iter().map(|step| match step {
                Step::Hooks(hooks) => hooks.len(),
                Step::Other(_) => 0,
            });
            sizes.collect::<Vec<_>>()
        };
        let pays = "before_delegation_shares_modified";
        let silent = "after_delegation_modified";
        assert_eq!(batches(&[pays, silent, "move", silent]), [3, 0]);
        assert_eq!(batches(&[pays, "move", pays, silent]), [1, 0, 2]);
        assert_eq!(batches(&["move", silent, "move"]), [0, 1, 0]);
        assert_eq!(batches(&["move", "after_validator_removed"]), [0, 1]);
    }

    fn state() -> MemStore {
        let mut state = MemStore::default();
        let pools = [BONDED, NOT_BONDED].map(module_address);
        for address in [&pools[0], &pools[1], &ALICE] {
            Accounts::create(&mut state, address).unwrap();
        }
        for (name, address) in [BONDED, NOT_BONDED].iter().zip(&pools) {
            let base = Accounts::get(&state, address).unwrap().unwrap();
            let account = Account::Module(ModuleAccount {
                base_account: Some(base.base().clone()),
                name: name.to_string(),
                permissions: vec!["burner".into(), "staking".into()],
            });
            Accounts::set(&mut state, address, &account).unwrap();
        }
        for address in [&pools[0], &pools[1], &ALICE] {
            let coins = [Coin::new(DENOM_UNIBI, U256::from(100))];
            NativeBank.mint(&mut state, address, &coins).unwrap();
        }
        state
    }

    fn run(
        state: &mut MemStore,
        signer: Option<&[u8]>,
        json: Value,
    ) -> wasm::Result<Vec<String>> {
        let gas = &mut TxGas::unbounded(u64::MAX);
        let mut events = vec![];
        apply_effect(signer, state, gas, &mut events, &effect(json))?;
        Ok(events.into_iter().map(|event| event.kind).collect())
    }

    fn balances(state: &MemStore) -> [u64; 3] {
        let addresses =
            [ALICE, module_address(BONDED), module_address(NOT_BONDED)];
        addresses.map(|address| {
            let balance = NativeBank.balance(state, &address, DENOM_UNIBI);
            balance.unwrap().to()
        })
    }

    #[test]
    fn staking_effects_move_coins_between_the_pools() {
        let mut state = state();
        let alice = encode_address(&ALICE);
        let coin = |amount: &str| json!({ "denom": "unibi", "amount": amount });

        let delegate = |amount| {
            json!({ "delegate_coins": {
                "delegator": alice, "pool": BONDED, "amount": coin(amount),
            } })
        };
        for signer in [None, Some(&[2; 20][..])] {
            let error = run(&mut state, signer, delegate("30")).unwrap_err();
            assert!(error.to_string().contains("unauthorized"), "{error}");
        }
        let error = run(&mut state, Some(&ALICE), delegate("101"));
        let error = error.unwrap_err().to_string();
        let text = "failed to delegate; 100unibi is smaller than 101unibi";
        assert!(error.contains(text), "{error}");
        assert_eq!(balances(&state), [100, 100, 100]);

        let kinds = run(&mut state, Some(&ALICE), delegate("30")).unwrap();
        assert_eq!(kinds, ["coin_spent", "wei_change", "coin_received"]);
        assert_eq!(balances(&state), [70, 130, 100]);

        let undelegate = json!({ "undelegate_coins": {
            "delegator": alice, "amount": coin("20"),
        } });
        let kinds = run(&mut state, None, undelegate).unwrap();
        assert_eq!(kinds, ["coin_spent", "coin_received", "wei_change"]);
        assert_eq!(balances(&state), [90, 130, 80]);

        let to = |pool| json!({ "to": pool, "amount": coin("5") });
        run(&mut state, None, json!({ "move_pool": to(NOT_BONDED) })).unwrap();
        assert_eq!(balances(&state), [90, 125, 85]);

        let burn = json!({ "burn": { "pool": BONDED, "amount": coin("25") } });
        run(&mut state, None, burn).unwrap();
        assert_eq!(balances(&state), [90, 100, 85]);
        let supply = NativeBank.supply(&state, DENOM_UNIBI).unwrap();
        assert_eq!(supply, U256::from(275));

        let other = json!({ "move_pool": to("distribution") });
        assert!(run(&mut state, None, other).is_err());
    }

    /// The text is from block 66 of a chain of Go nodes.
    #[test]
    fn a_delegation_names_the_pool_as_go_prints_it() {
        let mut state = state();
        let pool = module_address(BONDED);
        let mut account = Accounts::get(&state, &pool).unwrap().unwrap();
        account.base_mut().account_number = 7;
        Accounts::set(&mut state, &pool, &account).unwrap();
        let (_, text) = pool_account(&state, BONDED).unwrap();
        let event = wei_change("bank.DelegateCoins", &text, &ALICE);
        let want = format!(
            r#"base_account:<address:"nibi1fl48vsnmsdzcv85q5d2q4z5ajdha8yu3z7dksy" account_number:7 > name:"bonded_tokens_pool" permissions:"burner" permissions:"staking" , {}"#,
            encode_address(&ALICE)
        );
        assert_eq!(event.attributes[1].1, want);
    }

    #[test]
    fn a_role_spends_its_module_account_only_with_a_grant() {
        let mut state = state();
        let own = module_address("distribution");
        Accounts::create(&mut state, &own).unwrap();
        let coins = [Coin::new(DENOM_UNIBI, U256::from(9))];
        NativeBank.mint(&mut state, &own, &coins).unwrap();
        let send = |state: &mut MemStore, to: &[u8]| {
            let msg = json!({ "send_from_module": {
                "to": encode_address(to),
                "amount": [{ "denom": "unibi", "amount": "4" }],
            } });
            let msg = RawValue::from_string(msg.to_string()).unwrap();
            let gas = &mut TxGas::unbounded(u64::MAX);
            apply_grant(state, gas, &mut vec![], "x/distribution", &msg)
        };
        let error = send(&mut state, &ALICE).unwrap_err();
        assert!(error.to_string().contains("unauthorized"), "{error}");

        let grant = Grant {
            module: "distribution".into(),
            send_from_module: true,
        };
        state
            .set(&grant_key("x/distribution"), &grant.encode_to_vec())
            .unwrap();
        send(&mut state, &ALICE).unwrap();
        assert_eq!(balances(&state)[0], 104);
        assert!(send(&mut state, &module_address("evm")).is_err());
    }
}
