//! Moves money and records the events of each move.
//!
//! Each function matches one method of the Go keepers, with the same checks,
//! event order and final state. A failed operation can leave partial writes
//! behind, as in Go: the host drops the writes of a failed message.

use nibiru_std::cw::{Event, Int256, Storage, Uint256};

use crate::error::{ContractError, Result};
use crate::msg::{Coin, Output, WeiChange};
use crate::state::{self, Account, Minter, NET_WEI, NIBI, WEI_PER_UNIBI};

pub struct Ledger<'a> {
    pub store: &'a mut dyn Storage,
    pub events: Vec<Event>,
}

/// Requires valid SDK coins: positive amounts in strictly ascending denoms.
pub fn check_coins(coins: &[Coin]) -> Result<()> {
    for coin in coins {
        state::check_denom(&coin.denom)?;
    }
    if coins.iter().any(|coin| coin.amount.is_zero())
        || coins.windows(2).any(|pair| pair[0].denom >= pair[1].denom)
    {
        return Err(ContractError::InvalidCoins(coins_text(coins)));
    }
    Ok(())
}

fn coins_text(coins: &[Coin]) -> String {
    let coins: Vec<_> = coins
        .iter()
        .map(|coin| format!("{}{}", coin.amount, coin.denom))
        .collect();
    coins.join(",")
}

fn has_nibi(coins: &[Coin]) -> bool {
    coins.iter().any(|coin| coin.denom == NIBI)
}

impl<'a> Ledger<'a> {
    pub fn new(store: &'a mut dyn Storage) -> Self {
        Self {
            store,
            events: vec![],
        }
    }

    fn event(&mut self, name: &str, attributes: &[(&str, &str)]) {
        self.events.push(
            Event::new(name).add_attributes(attributes.iter().copied()),
        );
    }

    fn wei_change(&mut self, reason: &str, accounts: &[&str]) {
        self.event(
            "wei_change",
            &[
                ("wei_change_reason", reason),
                ("wei_change_addrs", &accounts.join(", ")),
            ],
        );
    }

    fn debit(
        &mut self,
        from: &Account,
        coins: &[Coin],
        locked: &[Coin],
    ) -> Result<()> {
        check_coins(coins)?;
        for Coin { denom, amount } in coins {
            let balance = state::balance(self.store, from, denom)?;
            let locked = locked
                .iter()
                .find(|coin| coin.denom == *denom)
                .map_or(Uint256::zero(), |coin| coin.amount);
            let spendable = balance.checked_sub(locked).map_err(|_| {
                ContractError::LockedExceedsBalance {
                    denom: denom.clone(),
                    locked,
                    balance,
                }
            })?;
            if spendable < *amount {
                return Err(ContractError::InsufficientFunds {
                    denom: denom.clone(),
                    spendable,
                    needed: *amount,
                });
            }
            let left = balance - *amount;
            state::set_balance(self.store, from, denom, balance, left);
        }
        self.spent(from, coins);
        Ok(())
    }

    fn credit(&mut self, to: &Account, coins: &[Coin]) -> Result<()> {
        check_coins(coins)?;
        for Coin { denom, amount } in coins {
            let balance = state::balance(self.store, to, denom)?;
            let total = balance.checked_add(*amount)?;
            state::set_balance(self.store, to, denom, balance, total);
        }
        self.received(to, coins);
        Ok(())
    }

    fn spent(&mut self, from: &Account, coins: &[Coin]) {
        self.event(
            "coin_spent",
            &[("spender", from.as_str()), ("amount", &coins_text(coins))],
        );
    }

    fn received(&mut self, to: &Account, coins: &[Coin]) {
        self.event(
            "coin_received",
            &[("receiver", to.as_str()), ("amount", &coins_text(coins))],
        );
    }

    /// Go `SendCoins`.
    pub fn transfer(
        &mut self,
        from: &Account,
        to: &Account,
        coins: &[Coin],
        locked: &[Coin],
    ) -> Result<()> {
        self.debit(from, coins, locked)?;
        self.credit(to, coins)?;
        self.transferred(from, to, coins);
        Ok(())
    }

    fn transferred(&mut self, from: &Account, to: &Account, coins: &[Coin]) {
        let (from, to) = (from.as_str(), to.as_str());
        self.event(
            "transfer",
            &[
                ("recipient", to),
                ("sender", from),
                ("amount", &coins_text(coins)),
            ],
        );
        if has_nibi(coins) {
            self.wei_change("bank.SendCoins", &[from, to]);
        }
        self.event("message", &[("sender", from)]);
    }

    /// Go `InputOutputCoins` with one input, which is all that
    /// `MsgMultiSend` allows. The input is the sum of the outputs.
    pub fn multi_send(
        &mut self,
        from: &Account,
        outputs: &[(Account, Output)],
        locked: &[Coin],
    ) -> Result<()> {
        let mut total: Vec<Coin> = vec![];
        for (_, Output { amount, .. }) in outputs {
            check_coins(amount)?;
            for coin in amount {
                match total.binary_search_by(|sum| sum.denom.cmp(&coin.denom)) {
                    Ok(at) => {
                        let sum = &mut total[at].amount;
                        *sum = sum.checked_add(coin.amount)?;
                    }
                    Err(at) => total.insert(at, coin.clone()),
                }
            }
        }
        self.debit(from, &total, locked)?;
        self.event("message", &[("sender", from.as_str())]);
        for (to, Output { amount, .. }) in outputs {
            self.credit(to, amount)?;
            self.event(
                "transfer",
                &[
                    ("recipient", to.as_str()),
                    ("amount", &coins_text(amount)),
                ],
            );
        }
        if has_nibi(&total) {
            let receivers = outputs
                .iter()
                .filter(|(_, output)| has_nibi(&output.amount))
                .map(|(to, _)| to.as_str());
            let accounts: Vec<_> =
                std::iter::once(from.as_str()).chain(receivers).collect();
            self.wei_change("bank.InputOutputCoins", &accounts);
        }
        Ok(())
    }

    /// Go `DelegateCoins`. Locked coins may be delegated.
    ///
    /// Go prints the pool's whole account record in the wei event. This
    /// prints its address.
    pub fn delegate(
        &mut self,
        delegator: &Account,
        pool: &Account,
        coins: &[Coin],
    ) -> Result<()> {
        self.debit(delegator, coins, &[])?;
        self.wei_change(
            "bank.DelegateCoins",
            &[pool.as_str(), delegator.as_str()],
        );
        self.credit(pool, coins)
    }

    /// Go `UndelegateCoins`, with the same change to the wei event.
    pub fn undelegate(
        &mut self,
        pool: &Account,
        delegator: &Account,
        coins: &[Coin],
    ) -> Result<()> {
        self.debit(pool, coins, &[])?;
        self.credit(delegator, coins)?;
        if has_nibi(coins) {
            self.wei_change(
                "bank.UndelegateCoins",
                &[pool.as_str(), delegator.as_str()],
            );
        }
        Ok(())
    }

    /// Go `MintCoins`, then `SendCoins` to `to` if given.
    ///
    /// The payout credits `to` directly. The minter's balance would rise and
    /// fall by the same amount, so only its events are recorded.
    pub fn mint(
        &mut self,
        minter: &Minter,
        coins: &[Coin],
        to: Option<&Account>,
    ) -> Result<()> {
        let account = Account::parse(&minter.account)?;
        check_coins(coins)?;
        if to.is_none() {
            self.credit(&account, coins)?;
        } else {
            self.received(&account, coins);
        }
        for Coin { denom, amount } in coins {
            let supply = state::supply(self.store, denom)?;
            let supply = supply.checked_add(*amount)?;
            state::set_supply(self.store, denom, supply);
        }
        self.event(
            "coinbase",
            &[("minter", account.as_str()), ("amount", &coins_text(coins))],
        );
        if has_nibi(coins) {
            self.wei_change("bank.MintCoins", &[account.as_str()]);
        }
        if let Some(to) = to {
            self.spent(&account, coins);
            self.credit(to, coins)?;
            self.transferred(&account, to, coins);
        }
        Ok(())
    }

    /// Go `BurnCoins`, after `SendCoins` from `from` if given. As in
    /// [`Ledger::mint`], the minter's own balance is then left alone.
    pub fn burn(
        &mut self,
        minter: &Minter,
        coins: &[Coin],
        from: Option<&Account>,
        locked: &[Coin],
    ) -> Result<()> {
        let account = Account::parse(&minter.account)?;
        if let Some(from) = from {
            self.debit(from, coins, locked)?;
            self.received(&account, coins);
            self.transferred(from, &account, coins);
            self.spent(&account, coins);
        } else {
            self.debit(&account, coins, &[])?;
        }
        for Coin { denom, amount } in coins {
            let supply = state::supply(self.store, denom)?;
            let supply = supply.checked_sub(*amount)?;
            state::set_supply(self.store, denom, supply);
        }
        self.event(
            "burn",
            &[("burner", account.as_str()), ("amount", &coins_text(coins))],
        );
        if has_nibi(coins) {
            self.wei_change("bank.BurnCoins", &[account.as_str()]);
        }
        Ok(())
    }

    /// Go `AddWei` and `SubWei`, in order. The net change is written once,
    /// and not at all when the changes cancel out.
    pub fn change_wei(&mut self, changes: &[WeiChange]) -> Result<()> {
        let mut added = Uint256::zero();
        let mut removed = Uint256::zero();
        for change in changes {
            let (address, amount, sum, reason) = match change {
                WeiChange::Add { address, wei } => {
                    (address, *wei, &mut added, "evm.AddWei")
                }
                WeiChange::Sub { address, wei } => {
                    (address, *wei, &mut removed, "evm.SubWei")
                }
            };
            let account = Account::parse(address)?;
            if amount.is_zero() {
                continue;
            }
            *sum = sum.checked_add(amount)?;
            match change {
                WeiChange::Add { .. } => self.add_wei(&account, amount)?,
                WeiChange::Sub { .. } => self.sub_wei(&account, amount)?,
            }
            self.wei_change(reason, &[account.as_str()]);
        }
        if added != removed {
            let net = NET_WEI.may_load(self.store)?.unwrap_or_default();
            let net = if added > removed {
                net.checked_add(signed(added - removed)?)?
            } else {
                net.checked_sub(signed(removed - added)?)?
            };
            NET_WEI.save(self.store, &net)?;
        }
        Ok(())
    }

    fn add_wei(&mut self, account: &Account, amount: Uint256) -> Result<()> {
        let one = Uint256::from(WEI_PER_UNIBI);
        let wei = state::wei(self.store, account)?.checked_add(amount)?;
        state::set_wei(self.store, account, wei % one);
        if wei >= one {
            let old = state::balance(self.store, account, NIBI)?;
            let new = old.checked_add(wei / one)?;
            // The balance in wei must fit 256 bits too.
            new.checked_mul(one)?.checked_add(wei % one)?;
            state::set_balance(self.store, account, NIBI, old, new);
        }
        Ok(())
    }

    fn sub_wei(&mut self, account: &Account, amount: Uint256) -> Result<()> {
        let one = Uint256::from(WEI_PER_UNIBI);
        let wei = state::wei(self.store, account)?;
        if wei >= amount {
            state::set_wei(self.store, account, wei - amount);
            return Ok(());
        }
        let old = state::balance(self.store, account, NIBI)?;
        let balance = old.checked_mul(one)?.checked_add(wei)?;
        let left = balance.checked_sub(amount).map_err(|_| {
            ContractError::InsufficientWei {
                balance,
                needed: amount,
            }
        })?;
        state::set_balance(self.store, account, NIBI, old, left / one);
        state::set_wei(self.store, account, left % one);
        Ok(())
    }
}

fn signed(amount: Uint256) -> Result<Int256> {
    let bytes = amount.to_be_bytes();
    if bytes[0] >= 0x80 {
        return Err(ContractError::InvalidCoins(format!("{amount} wei")));
    }
    Ok(Int256::from_be_bytes(bytes))
}
