//! Balances. NIBI has two parts: whole micronibi in the bank balance and a
//! remainder below 10^12 wei beside it. Rules are those of
//! `x/bank/keeper/nibiru_ext.go` and `send.go`.

use nibiru_node_types::{BlockCtx, Event, KvRead, KvWrite};
use ruint::aliases::U256;

use crate::coin::parse_amount;
use crate::keys::has;
use crate::{
    bech32_address, coins_to_string, sdk, store_key, validate_coins, Accounts, Coin, Error, Result,
    DENOM_UNIBI,
};

const STORE: &str = "bank";
/// Cleared every block. The commit step must not hash or persist it.
const TRANSIENT_STORE: &str = "transient_bank";
const SUPPLY: &[u8] = &[0x00];
const BALANCES: &[u8] = &[0x02];
const DENOM_ADDRESS: &[u8] = &[0x03];
const WEI_REMAINDER: &[u8] = &[15];
const WEI_BLOCK_DELTA: &[u8] = &[16];

pub const WEI_PER_UNIBI: U256 = U256::from_limbs([1_000_000_000_000, 0, 0, 0]);

/// Balance operations for ante, the Wasm host and the EVM. Addresses are raw
/// bytes. Writes land on the store passed in, so the caller's branch decides
/// whether they survive. On an error the caller discards the branch.
///
/// Methods return the events Go emits, in order, for the caller to record.
/// Permission checks (module minter and burner roles, blocked recipients,
/// send-enabled denoms) belong to the caller, as they do in Go's `SendCoins`.
pub trait Bank {
    fn balance(&self, store: &dyn KvRead, addr: &[u8], denom: &str) -> Result<U256>;

    /// The whole NIBI balance in wei: `unibi * 10^12 + remainder`.
    fn wei_balance(&self, store: &dyn KvRead, addr: &[u8]) -> Result<U256>;

    fn supply(&self, store: &dyn KvRead, denom: &str) -> Result<U256>;

    /// Adds wei without creating an account or changing the supply.
    fn add_wei(&self, store: &mut dyn KvWrite, addr: &[u8], wei: U256) -> Result<Vec<Event>>;

    /// Takes wei, borrowing from micronibi. Ignores vesting locks, as Go does.
    fn sub_wei(&self, store: &mut dyn KvWrite, addr: &[u8], wei: U256) -> Result<Vec<Event>>;

    /// Moves coins, respects vesting locks at the block time, and creates the
    /// recipient's account when it has none.
    fn send(
        &self,
        ctx: &BlockCtx,
        store: &mut dyn KvWrite,
        from: &[u8],
        to: &[u8],
        coins: &[Coin],
    ) -> Result<Vec<Event>>;

    /// Creates coins at `addr` and raises the supply.
    fn mint(&self, store: &mut dyn KvWrite, addr: &[u8], coins: &[Coin]) -> Result<Vec<Event>>;

    /// Destroys spendable coins of `addr` and lowers the supply.
    fn burn(
        &self,
        ctx: &BlockCtx,
        store: &mut dyn KvWrite,
        addr: &[u8],
        coins: &[Coin],
    ) -> Result<Vec<Event>>;
}

/// The bank over the Go node's record layout.
#[derive(Clone, Copy, Debug, Default)]
pub struct NativeBank;

impl Bank for NativeBank {
    fn balance(&self, store: &dyn KvRead, addr: &[u8], denom: &str) -> Result<U256> {
        amount_at(store, &balance_key(addr, denom)?)
    }

    fn wei_balance(&self, store: &dyn KvRead, addr: &[u8]) -> Result<U256> {
        let rest = remainder(store, addr)?;
        self.balance(store, addr, DENOM_UNIBI)?
            .checked_mul(WEI_PER_UNIBI)
            .and_then(|wei| wei.checked_add(rest))
            .ok_or_else(|| Error::corrupt("wei balance"))
    }

    fn supply(&self, store: &dyn KvRead, denom: &str) -> Result<U256> {
        amount_at(store, &supply_key(denom))
    }

    fn add_wei(&self, store: &mut dyn KvWrite, addr: &[u8], wei: U256) -> Result<Vec<Event>> {
        if wei.is_zero() {
            return Ok(vec![]);
        }
        let total = self
            .wei_balance(store, addr)?
            .checked_add(wei)
            .ok_or_else(|| sdk::internal("AddWeiError: balance overflow"))?;
        set_wei_balance(store, addr, total)?;
        shift_wei_block_delta(store, |delta| delta.wrapping_add(wei))?;
        Ok(vec![wei_change("evm.AddWei", &[addr])])
    }

    fn sub_wei(&self, store: &mut dyn KvWrite, addr: &[u8], wei: U256) -> Result<Vec<Event>> {
        if wei.is_zero() {
            return Ok(vec![]);
        }
        let balance = self.wei_balance(store, addr)?;
        let total = balance.checked_sub(wei).ok_or_else(|| {
            sdk::internal(format!(
                "SubWeiError: insufficient funds {{ balance: {balance}, amtWei: {wei} }}"
            ))
        })?;
        set_wei_balance(store, addr, total)?;
        shift_wei_block_delta(store, |delta| delta.wrapping_sub(wei))?;
        Ok(vec![wei_change("evm.SubWei", &[addr])])
    }

    fn send(
        &self,
        ctx: &BlockCtx,
        store: &mut dyn KvWrite,
        from: &[u8],
        to: &[u8],
        coins: &[Coin],
    ) -> Result<Vec<Event>> {
        let spent = self.sub_coins(ctx, store, from, coins)?;
        let received = self.add_coins(store, to, coins)?;
        if !Accounts::has(store, to)? {
            Accounts::create(store, to)?;
        }
        let sender = bech32_address(from);
        let mut events = vec![
            spent,
            received,
            event(
                "transfer",
                &[
                    ("recipient", &bech32_address(to)),
                    ("sender", &sender),
                    ("amount", &coins_to_string(coins)),
                ],
            ),
        ];
        if has_unibi(coins) {
            events.push(wei_change("bank.SendCoins", &[from, to]));
        }
        events.push(event("message", &[("sender", &sender)]));
        Ok(events)
    }

    fn mint(&self, store: &mut dyn KvWrite, addr: &[u8], coins: &[Coin]) -> Result<Vec<Event>> {
        let received = self.add_coins(store, addr, coins)?;
        for coin in coins {
            let supply = self
                .supply(store, &coin.denom)?
                .checked_add(coin.amount)
                .ok_or_else(|| sdk::invalid_coins("supply overflow"))?;
            set_amount(store, &supply_key(&coin.denom), supply)?;
        }
        Ok(supply_events(received, "coinbase", "minter", "bank.MintCoins", addr, coins))
    }

    fn burn(
        &self,
        ctx: &BlockCtx,
        store: &mut dyn KvWrite,
        addr: &[u8],
        coins: &[Coin],
    ) -> Result<Vec<Event>> {
        let spent = self.sub_coins(ctx, store, addr, coins)?;
        for coin in coins {
            let supply = self
                .supply(store, &coin.denom)?
                .checked_sub(coin.amount)
                .ok_or_else(|| Error::corrupt("supply is below a balance"))?;
            set_amount(store, &supply_key(&coin.denom), supply)?;
        }
        Ok(supply_events(spent, "burn", "burner", "bank.BurnCoins", addr, coins))
    }
}

impl NativeBank {
    fn sub_coins(
        &self,
        ctx: &BlockCtx,
        store: &mut dyn KvWrite,
        addr: &[u8],
        coins: &[Coin],
    ) -> Result<Event> {
        validate_coins(coins).map_err(|_| sdk::invalid_coins(coins_to_string(coins)))?;
        let account = Accounts::get(store, addr)?;
        let now = ctx.time_unix_nanos.div_euclid(1_000_000_000);
        for coin in coins {
            let balance = self.balance(store, addr, &coin.denom)?;
            let locked = match &account {
                Some(account) => account.locked(&coin.denom, now)?,
                None => U256::ZERO,
            };
            let show = |amount: U256| Coin::new(coin.denom.clone(), amount).to_string();
            let spendable = balance.checked_sub(locked).ok_or_else(|| {
                sdk::insufficient_funds(format!(
                    "locked amount exceeds account balance funds: {} > {}",
                    show(locked),
                    show(balance)
                ))
            })?;
            if spendable < coin.amount {
                // Go prints a coin set here, and a set never holds a zero.
                let text = if spendable.is_zero() { String::new() } else { show(spendable) };
                return Err(sdk::insufficient_funds(format!(
                    "spendable balance {text} is smaller than {coin}"
                )));
            }
            set_balance(store, addr, &coin.denom, balance - coin.amount)?;
        }
        Ok(coins_event("coin_spent", "spender", addr, coins))
    }

    fn add_coins(&self, store: &mut dyn KvWrite, addr: &[u8], coins: &[Coin]) -> Result<Event> {
        validate_coins(coins).map_err(|_| sdk::invalid_coins(coins_to_string(coins)))?;
        for coin in coins {
            let balance = self
                .balance(store, addr, &coin.denom)?
                .checked_add(coin.amount)
                .ok_or_else(|| sdk::invalid_coins("balance overflow"))?;
            set_balance(store, addr, &coin.denom, balance)?;
        }
        Ok(coins_event("coin_received", "receiver", addr, coins))
    }
}

/// The net of `add_wei` and `sub_wei` since the last call, as `(is_negative,
/// magnitude)`. The EVM reads it once at the end of each block.
pub fn take_wei_block_delta(store: &mut dyn KvWrite) -> Result<(bool, U256)> {
    let key = wei_block_delta_key();
    let delta = word_at(store, &key)?;
    store.delete(&key)?;
    let negative = delta.bit(255);
    Ok((negative, if negative { delta.wrapping_neg() } else { delta }))
}

/// Keeps the delta as a two's complement word.
fn shift_wei_block_delta(store: &mut dyn KvWrite, f: impl Fn(U256) -> U256) -> Result<()> {
    let key = wei_block_delta_key();
    let delta = f(word_at(store, &key)?);
    Ok(store.set(&key, &delta.to_be_bytes::<32>())?)
}

fn wei_block_delta_key() -> Vec<u8> {
    store_key(TRANSIENT_STORE, &[WEI_BLOCK_DELTA, &0u64.to_be_bytes()])
}

fn length_prefixed(addr: &[u8]) -> Result<Vec<u8>> {
    let len = u8::try_from(addr.len())
        .map_err(|_| sdk::invalid_address(format!("address length {} exceeds 255", addr.len())))?;
    Ok([&[len], addr].concat())
}

fn balance_key(addr: &[u8], denom: &str) -> Result<Vec<u8>> {
    Ok(store_key(STORE, &[BALANCES, &length_prefixed(addr)?, denom.as_bytes()]))
}

fn supply_key(denom: &str) -> Vec<u8> {
    store_key(STORE, &[SUPPLY, denom.as_bytes()])
}

fn remainder_key(addr: &[u8]) -> Vec<u8> {
    store_key(STORE, &[WEI_REMAINDER, bech32_address(addr).as_bytes(), &[0]])
}

fn amount_at(store: &dyn KvRead, key: &[u8]) -> Result<U256> {
    store.get(key)?.map_or(Ok(U256::ZERO), |bytes| parse_amount(&bytes))
}

fn set_amount(store: &mut dyn KvWrite, key: &[u8], amount: U256) -> Result<()> {
    Ok(if amount.is_zero() {
        store.delete(key)?
    } else {
        store.set(key, amount.to_string().as_bytes())?
    })
}

fn word_at(store: &dyn KvRead, key: &[u8]) -> Result<U256> {
    match store.get(key)? {
        None => Ok(U256::ZERO),
        Some(bytes) if bytes.len() == 32 => Ok(U256::from_be_slice(&bytes)),
        Some(_) => Err(Error::corrupt("wei amount")),
    }
}

fn remainder(store: &dyn KvRead, addr: &[u8]) -> Result<U256> {
    word_at(store, &remainder_key(addr))
}

/// Writes the balance and the index of holders by denom.
fn set_balance(store: &mut dyn KvWrite, addr: &[u8], denom: &str, amount: U256) -> Result<()> {
    let index = store_key(STORE, &[DENOM_ADDRESS, denom.as_bytes(), &[0], &length_prefixed(addr)?]);
    set_amount(store, &balance_key(addr, denom)?, amount)?;
    if amount.is_zero() {
        store.delete(&index)?;
    } else if !has(store, &index)? {
        store.set(&index, &[0])?;
    }
    Ok(())
}

fn set_wei_balance(store: &mut dyn KvWrite, addr: &[u8], wei: U256) -> Result<()> {
    let (unibi, rest) = wei.div_rem(WEI_PER_UNIBI);
    if amount_at(store, &balance_key(addr, DENOM_UNIBI)?)? != unibi {
        set_balance(store, addr, DENOM_UNIBI, unibi)?;
    }
    if remainder(store, addr)? != rest {
        let key = remainder_key(addr);
        if rest.is_zero() {
            store.delete(&key)?;
        } else {
            store.set(&key, &rest.to_be_bytes::<32>())?;
        }
    }
    Ok(())
}

fn has_unibi(coins: &[Coin]) -> bool {
    coins.iter().any(|c| c.denom == DENOM_UNIBI)
}

fn event(kind: &str, attributes: &[(&str, &str)]) -> Event {
    Event {
        kind: kind.to_string(),
        attributes: attributes.iter().map(|(k, v)| (k.to_string(), v.to_string())).collect(),
    }
}

fn coins_event(kind: &str, role: &str, addr: &[u8], coins: &[Coin]) -> Event {
    event(kind, &[(role, &bech32_address(addr)), ("amount", &coins_to_string(coins))])
}

fn wei_change(reason: &str, addrs: &[&[u8]]) -> Event {
    let addrs = addrs.iter().map(|a| bech32_address(a)).collect::<Vec<_>>().join(", ");
    event("wei_change", &[("wei_change_reason", reason), ("wei_change_addrs", &addrs)])
}

fn supply_events(
    moved: Event,
    kind: &str,
    role: &str,
    reason: &str,
    addr: &[u8],
    coins: &[Coin],
) -> Vec<Event> {
    let mut events = vec![moved, coins_event(kind, role, addr, coins)];
    if has_unibi(coins) {
        events.push(wei_change(reason, &[addr]));
    }
    events
}

#[cfg(test)]
#[path = "bank_test.rs"]
mod bank_test;
