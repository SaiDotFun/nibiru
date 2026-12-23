//! Balances. NIBI has two parts: whole micronibi in the bank balance and a
//! remainder below 10^12 wei beside it. Rules are those of
//! `x/bank/keeper/nibiru_ext.go` and `send.go`.

use nibiru_node_types::{Event, KvRead, KvWrite};
use ruint::aliases::U256;

use crate::coin::parse_amount;
use crate::keys::{has, key};
use crate::{
    bech32_address, coins_to_string, sdk, validate_coins, Accounts, Coin, Error,
    Result, DENOM_UNIBI,
};

pub(crate) const STORE: &str = "bank";
/// Cleared every block. The commit step must not hash or persist it.
const TRANSIENT_STORE: &str = "transient_bank";
pub(crate) const SUPPLY: &[u8] = &[0x00];
pub(crate) const BALANCES: &[u8] = &[0x02];
const DENOM_ADDRESS: &[u8] = &[0x03];
const WEI_REMAINDER: &[u8] = &[15];
const WEI_BLOCK_DELTA: &[u8] = &[16];

pub const WEI_PER_UNIBI: U256 = U256::from_limbs([1_000_000_000_000, 0, 0, 0]);

/// Balance operations for ante, the Wasm host and the EVM. Addresses are raw
/// bytes. Writes land on the store passed in, so the caller's branch decides
/// whether they survive. On an error the caller discards the branch.
///
/// Methods return the events Go emits, in order, for the caller to record. An
/// amount over 256 bits is `sdk::panicked`, because Go's integers panic there.
/// Permission checks (module minter and burner roles, blocked recipients,
/// send-enabled denoms) belong to the caller, as they do in Go's `SendCoins`.
pub trait Bank {
    fn balance(
        &self,
        store: &dyn KvRead,
        addr: &[u8],
        denom: &str,
    ) -> Result<U256>;

    /// The whole NIBI balance in wei: `unibi * 10^12 + remainder`.
    fn wei_balance(&self, store: &dyn KvRead, addr: &[u8]) -> Result<U256>;

    fn supply(&self, store: &dyn KvRead, denom: &str) -> Result<U256>;

    /// Adds wei without creating an account or changing the supply.
    fn add_wei(
        &self,
        store: &mut dyn KvWrite,
        addr: &[u8],
        wei: U256,
    ) -> Result<Vec<Event>>;

    /// Takes wei, borrowing from micronibi.
    fn sub_wei(
        &self,
        store: &mut dyn KvWrite,
        addr: &[u8],
        wei: U256,
    ) -> Result<Vec<Event>>;

    /// Moves coins and creates the recipient's account when it has none.
    fn send(
        &self,
        store: &mut dyn KvWrite,
        from: &[u8],
        to: &[u8],
        coins: &[Coin],
    ) -> Result<Vec<Event>>;

    /// Creates coins at `addr` and raises the supply.
    fn mint(
        &self,
        store: &mut dyn KvWrite,
        addr: &[u8],
        coins: &[Coin],
    ) -> Result<Vec<Event>>;

    /// Destroys coins of `addr` and lowers the supply.
    fn burn(
        &self,
        store: &mut dyn KvWrite,
        addr: &[u8],
        coins: &[Coin],
    ) -> Result<Vec<Event>>;
}

/// The bank over the Go node's record layout.
#[derive(Clone, Copy, Debug, Default)]
pub struct NativeBank;

impl Bank for NativeBank {
    fn balance(
        &self,
        store: &dyn KvRead,
        addr: &[u8],
        denom: &str,
    ) -> Result<U256> {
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

    fn add_wei(
        &self,
        store: &mut dyn KvWrite,
        addr: &[u8],
        wei: U256,
    ) -> Result<Vec<Event>> {
        if wei.is_zero() {
            return Ok(vec![]);
        }
        let overflow = || sdk::internal("AddWeiError: balance overflow");
        let rest = remainder(store, addr)?
            .checked_add(wei)
            .ok_or_else(overflow)?;
        if rest < WEI_PER_UNIBI {
            change_remainder(store, addr, rest)?;
        } else {
            let total = self
                .wei_balance(store, addr)?
                .checked_add(wei)
                .ok_or_else(overflow)?;
            set_wei_balance(store, addr, total)?;
        }
        shift_wei_block_delta(store, false, wei)?;
        Ok(vec![wei_change("evm.AddWei", &[addr])])
    }

    fn sub_wei(
        &self,
        store: &mut dyn KvWrite,
        addr: &[u8],
        wei: U256,
    ) -> Result<Vec<Event>> {
        if wei.is_zero() {
            return Ok(vec![]);
        }
        if let Some(rest) = remainder(store, addr)?.checked_sub(wei) {
            change_remainder(store, addr, rest)?;
        } else {
            let balance = self.wei_balance(store, addr)?;
            let total = balance.checked_sub(wei).ok_or_else(|| {
                sdk::internal(format!(
                    "SubWeiError: insufficient funds {{ balance: {balance}, amtWei: {wei} }}"
                ))
            })?;
            set_wei_balance(store, addr, total)?;
        }
        shift_wei_block_delta(store, true, wei)?;
        Ok(vec![wei_change("evm.SubWei", &[addr])])
    }

    fn send(
        &self,
        store: &mut dyn KvWrite,
        from: &[u8],
        to: &[u8],
        coins: &[Coin],
    ) -> Result<Vec<Event>> {
        let spent = self.sub_coins(store, from, coins)?;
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

    fn mint(
        &self,
        store: &mut dyn KvWrite,
        addr: &[u8],
        coins: &[Coin],
    ) -> Result<Vec<Event>> {
        let received = self.add_coins(store, addr, coins)?;
        for coin in coins {
            let supply = self
                .supply(store, &coin.denom)?
                .checked_add(coin.amount)
                .ok_or_else(|| sdk::panicked("integer overflow"))?;
            set_amount(store, &supply_key(&coin.denom), supply)?;
        }
        Ok(supply_events(
            received,
            "coinbase",
            "minter",
            "bank.MintCoins",
            addr,
            coins,
        ))
    }

    fn burn(
        &self,
        store: &mut dyn KvWrite,
        addr: &[u8],
        coins: &[Coin],
    ) -> Result<Vec<Event>> {
        let spent = self.sub_coins(store, addr, coins)?;
        for coin in coins {
            let supply = self
                .supply(store, &coin.denom)?
                .checked_sub(coin.amount)
                .ok_or_else(|| Error::corrupt("supply is below a balance"))?;
            set_amount(store, &supply_key(&coin.denom), supply)?;
        }
        Ok(supply_events(
            spent,
            "burn",
            "burner",
            "bank.BurnCoins",
            addr,
            coins,
        ))
    }
}

impl NativeBank {
    pub(crate) fn sub_coins(
        &self,
        store: &mut dyn KvWrite,
        addr: &[u8],
        coins: &[Coin],
    ) -> Result<Event> {
        validate_coins(coins)
            .map_err(|_| sdk::invalid_coins(coins_to_string(coins)))?;
        // Go looks for vesting locks here. No Nibiru account type has them, but
        // the read costs gas.
        Accounts::get(store, addr)?;
        for coin in coins {
            let balance = self.balance(store, addr, &coin.denom)?;
            if balance < coin.amount {
                // Go prints a coin set here, and a set never holds a zero.
                let text = match balance {
                    U256::ZERO => String::new(),
                    _ => Coin::new(coin.denom.clone(), balance).to_string(),
                };
                return Err(sdk::insufficient_funds(format!(
                    "spendable balance {text} is smaller than {coin}"
                )));
            }
            set_balance(store, addr, &coin.denom, balance - coin.amount)?;
        }
        Ok(coins_event("coin_spent", "spender", addr, coins))
    }

    pub(crate) fn add_coins(
        &self,
        store: &mut dyn KvWrite,
        addr: &[u8],
        coins: &[Coin],
    ) -> Result<Event> {
        validate_coins(coins)
            .map_err(|_| sdk::invalid_coins(coins_to_string(coins)))?;
        for coin in coins {
            let balance = self
                .balance(store, addr, &coin.denom)?
                .checked_add(coin.amount)
                .ok_or_else(|| sdk::panicked("integer overflow"))?;
            set_balance(store, addr, &coin.denom, balance)?;
        }
        Ok(coins_event("coin_received", "receiver", addr, coins))
    }
}

/// The net of `add_wei` and `sub_wei` since the last call, as `(is_negative,
/// magnitude)`. The EVM reads it once at the end of each block.
pub fn take_wei_block_delta(store: &mut dyn KvWrite) -> Result<(bool, U256)> {
    let key = wei_block_delta_key();
    let delta = wei_block_delta(store, &key)?;
    store.delete(&key)?;
    Ok(delta)
}

/// Go keeps the delta as signed decimal text, and its length costs gas.
fn wei_block_delta(store: &dyn KvRead, key: &[u8]) -> Result<(bool, U256)> {
    let Some(text) = store.get(key)? else {
        return Ok((false, U256::ZERO));
    };
    Ok(match text.strip_prefix(b"-") {
        Some(size) => (true, parse_amount(size)?),
        None => (false, parse_amount(&text)?),
    })
}

fn shift_wei_block_delta(
    store: &mut dyn KvWrite,
    negative: bool,
    wei: U256,
) -> Result<()> {
    let key = wei_block_delta_key();
    let (was_negative, size) = wei_block_delta(store, &key)?;
    let (negative, size) = if was_negative == negative {
        let sum = size.checked_add(wei);
        (
            negative,
            sum.ok_or_else(|| sdk::panicked("integer overflow"))?,
        )
    } else if size > wei {
        (was_negative, size - wei)
    } else {
        (negative && size != wei, wei - size)
    };
    let sign = if negative { "-" } else { "" };
    Ok(store.set(&key, format!("{sign}{size}").as_bytes())?)
}

fn wei_block_delta_key() -> Vec<u8> {
    key(TRANSIENT_STORE, &[WEI_BLOCK_DELTA, &0u64.to_be_bytes()])
}

fn length_prefixed(addr: &[u8]) -> Result<Vec<u8>> {
    let len = u8::try_from(addr.len()).map_err(|_| {
        sdk::invalid_address(format!(
            "address length {} exceeds 255",
            addr.len()
        ))
    })?;
    Ok([&[len], addr].concat())
}

fn balance_key(addr: &[u8], denom: &str) -> Result<Vec<u8>> {
    Ok(key(
        STORE,
        &[BALANCES, &length_prefixed(addr)?, denom.as_bytes()],
    ))
}

pub(crate) fn supply_key(denom: &str) -> Vec<u8> {
    key(STORE, &[SUPPLY, denom.as_bytes()])
}

fn remainder_key(addr: &[u8]) -> Vec<u8> {
    key(
        STORE,
        &[WEI_REMAINDER, bech32_address(addr).as_bytes(), &[0]],
    )
}

fn amount_at(store: &dyn KvRead, key: &[u8]) -> Result<U256> {
    store
        .get(key)?
        .map_or(Ok(U256::ZERO), |bytes| parse_amount(&bytes))
}

pub(crate) fn set_amount(
    store: &mut dyn KvWrite,
    key: &[u8],
    amount: U256,
) -> Result<()> {
    if amount.is_zero() {
        store.delete(key)?;
    } else {
        store.set(key, amount.to_string().as_bytes())?;
    }
    Ok(())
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
pub(crate) fn set_balance(
    store: &mut dyn KvWrite,
    addr: &[u8],
    denom: &str,
    amount: U256,
) -> Result<()> {
    let index = key(
        STORE,
        &[
            DENOM_ADDRESS,
            denom.as_bytes(),
            &[0],
            &length_prefixed(addr)?,
        ],
    );
    set_amount(store, &balance_key(addr, denom)?, amount)?;
    if amount.is_zero() {
        store.delete(&index)?;
    } else if !has(store, &index)? {
        store.set(&index, &[0])?;
    }
    Ok(())
}

/// Writes both parts. Like Go, it does not look whether the first one changed.
fn set_wei_balance(
    store: &mut dyn KvWrite,
    addr: &[u8],
    wei: U256,
) -> Result<()> {
    let (unibi, rest) = wei.div_rem(WEI_PER_UNIBI);
    set_balance(store, addr, DENOM_UNIBI, unibi)?;
    change_remainder(store, addr, rest)
}

fn change_remainder(
    store: &mut dyn KvWrite,
    addr: &[u8],
    rest: U256,
) -> Result<()> {
    if remainder(store, addr)? != rest {
        set_remainder(store, addr, rest)?;
    }
    Ok(())
}

pub(crate) fn set_remainder(
    store: &mut dyn KvWrite,
    addr: &[u8],
    wei: U256,
) -> Result<()> {
    let key = remainder_key(addr);
    if wei.is_zero() {
        // The look before the delete costs gas in Go's collections.
        if has(store, &key)? {
            store.delete(&key)?;
        }
    } else {
        store.set(&key, &wei.to_be_bytes::<32>())?;
    }
    Ok(())
}

fn has_unibi(coins: &[Coin]) -> bool {
    coins.iter().any(|c| c.denom == DENOM_UNIBI)
}

pub(crate) fn event(kind: &str, attributes: &[(&str, &str)]) -> Event {
    Event {
        kind: kind.to_string(),
        attributes: attributes
            .iter()
            .map(|(k, v)| (k.to_string(), v.to_string()))
            .collect(),
    }
}

fn coins_event(kind: &str, role: &str, addr: &[u8], coins: &[Coin]) -> Event {
    event(
        kind,
        &[
            (role, &bech32_address(addr)),
            ("amount", &coins_to_string(coins)),
        ],
    )
}

fn wei_change(reason: &str, addrs: &[&[u8]]) -> Event {
    let addrs = addrs
        .iter()
        .map(|a| bech32_address(a))
        .collect::<Vec<_>>()
        .join(", ");
    event(
        "wei_change",
        &[("wei_change_reason", reason), ("wei_change_addrs", &addrs)],
    )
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
