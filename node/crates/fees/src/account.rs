//! The `acc` store: accounts by address, the number index and the counter.

use nibiru_node_types::{KvRead, KvWrite};
use nibiru_std::proto::cosmos::auth::v1beta1::{BaseAccount, ModuleAccount};
use nibiru_std::proto::cosmos::vesting::v1beta1::{
    BaseVestingAccount, ContinuousVestingAccount, DelayedVestingAccount, PeriodicVestingAccount,
    PermanentLockedAccount,
};
use prost::Message;
use ruint::aliases::{U256, U512};
use sha2::{Digest, Sha256};

use crate::coin::proto_amount_of;
use crate::keys::has;
use crate::{bech32_address, store_key, Error, Result};

const STORE: &str = "acc";
const NUMBER_COUNTER: &[u8] = b"globalAccountNumber";
const EMPTY_CODE_HASH: &str = "0xc5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470";

/// The module account that receives transaction fees.
pub const FEE_COLLECTOR: &str = "fee_collector";

/// `authtypes.NewModuleAddress`.
pub fn module_address(name: &str) -> [u8; 20] {
    Sha256::digest(name.as_bytes())[..20].try_into().expect("20 of 32 bytes")
}

/// The wrapper every account is stored in. `prost_types::Any` is the same
/// message, but this crate needs no other type from there.
#[derive(Clone, PartialEq, Message)]
struct StoredAny {
    #[prost(string, tag = "1")]
    type_url: String,
    #[prost(bytes = "vec", tag = "2")]
    value: Vec<u8>,
}

/// `eth.types.v1.EthAccount`. nibiru-std has the file but does not export it.
#[derive(Clone, PartialEq, Message)]
pub struct EthAccount {
    #[prost(message, optional, tag = "1")]
    pub base_account: Option<BaseAccount>,
    #[prost(string, tag = "2")]
    pub code_hash: String,
}

#[derive(Clone, PartialEq, Message)]
struct UInt64Value {
    #[prost(uint64, tag = "1")]
    value: u64,
}

macro_rules! accounts {
    ($($variant:ident($ty:ty) = $url:literal, |$a:ident| $base:expr;)*) => {
        /// An account as the Go node stores it.
        #[derive(Clone, Debug, PartialEq)]
        pub enum Account { $($variant($ty),)* }

        impl Account {
            fn decode(bytes: &[u8]) -> Result<Self> {
                let any = StoredAny::decode(bytes).map_err(Error::corrupt)?;
                let account = match any.type_url.as_str() {
                    $($url => Account::$variant(
                        <$ty>::decode(any.value.as_slice()).map_err(Error::corrupt)?,
                    ),)*
                    url => return Err(Error::corrupt(format!("account type {url}"))),
                };
                if account.base_ref().is_none() {
                    return Err(Error::corrupt("account without a base account"));
                }
                Ok(account)
            }

            fn encode(&self) -> Vec<u8> {
                let (url, value) = match self {
                    $(Account::$variant(a) => ($url, a.encode_to_vec()),)*
                };
                StoredAny { type_url: url.to_string(), value }.encode_to_vec()
            }

            fn base_ref(&self) -> Option<&BaseAccount> {
                match self { $(Account::$variant($a) => $base,)* }
            }

            /// The base account, for changes to the sequence or public key.
            pub fn base_mut(&mut self) -> &mut BaseAccount {
                accounts!(@mut self $($variant)*)
            }
        }
    };
    (@mut $self:ident Base Module Eth $($vesting:ident)*) => {
        match $self {
            Account::Base(a) => a,
            Account::Module(a) => a.base_account.get_or_insert_with(Default::default),
            Account::Eth(a) => a.base_account.get_or_insert_with(Default::default),
            $(Account::$vesting(a) => a
                .base_vesting_account
                .get_or_insert_with(Default::default)
                .base_account
                .get_or_insert_with(Default::default),)*
        }
    };
}

accounts! {
    Base(BaseAccount) = "/cosmos.auth.v1beta1.BaseAccount", |a| Some(a);
    Module(ModuleAccount) = "/cosmos.auth.v1beta1.ModuleAccount", |a| a.base_account.as_ref();
    Eth(EthAccount) = "/eth.types.v1.EthAccount", |a| a.base_account.as_ref();
    Continuous(ContinuousVestingAccount) = "/cosmos.vesting.v1beta1.ContinuousVestingAccount",
        |a| a.base_vesting_account.as_ref()?.base_account.as_ref();
    Delayed(DelayedVestingAccount) = "/cosmos.vesting.v1beta1.DelayedVestingAccount",
        |a| a.base_vesting_account.as_ref()?.base_account.as_ref();
    Periodic(PeriodicVestingAccount) = "/cosmos.vesting.v1beta1.PeriodicVestingAccount",
        |a| a.base_vesting_account.as_ref()?.base_account.as_ref();
    PermanentLocked(PermanentLockedAccount) = "/cosmos.vesting.v1beta1.PermanentLockedAccount",
        |a| a.base_vesting_account.as_ref()?.base_account.as_ref();
}

impl Account {
    pub fn base(&self) -> &BaseAccount {
        self.base_ref().expect("decode and the constructors set the base account")
    }

    fn vesting(&self) -> Option<&BaseVestingAccount> {
        match self {
            Account::Base(_) | Account::Module(_) | Account::Eth(_) => None,
            Account::Continuous(a) => a.base_vesting_account.as_ref(),
            Account::Delayed(a) => a.base_vesting_account.as_ref(),
            Account::Periodic(a) => a.base_vesting_account.as_ref(),
            Account::PermanentLocked(a) => a.base_vesting_account.as_ref(),
        }
    }

    /// The amount of `denom` this account may not send at `unix_time`.
    pub fn locked(&self, denom: &str, unix_time: i64) -> Result<U256> {
        let Some(base) = self.vesting() else { return Ok(U256::ZERO) };
        let original = proto_amount_of(&base.original_vesting, denom)?;
        let vested = match self {
            Account::PermanentLocked(_) => U256::ZERO,
            _ if unix_time >= base.end_time => original,
            Account::Continuous(a) if unix_time > a.start_time => {
                vested_linear(original, unix_time - a.start_time, base.end_time - a.start_time)?
            }
            Account::Periodic(a) if unix_time > a.start_time => {
                let (mut start, mut sum) = (a.start_time, U256::ZERO);
                for period in &a.vesting_periods {
                    if unix_time - start < period.length {
                        break;
                    }
                    sum = sum
                        .checked_add(proto_amount_of(&period.amount, denom)?)
                        .ok_or_else(|| Error::corrupt("vesting periods overflow"))?;
                    start += period.length;
                }
                sum
            }
            _ => U256::ZERO,
        };
        let vesting = original
            .checked_sub(vested)
            .ok_or_else(|| Error::corrupt("vested more than the original amount"))?;
        Ok(vesting.saturating_sub(proto_amount_of(&base.delegated_vesting, denom)?))
    }
}

/// `amount * (elapsed / duration)` in `LegacyDec` arithmetic: 18 decimals, and
/// every step rounds half to even.
fn vested_linear(amount: U256, elapsed: i64, duration: i64) -> Result<U256> {
    const E18: u64 = 1_000_000_000_000_000_000;
    let one = U512::from(E18);
    let round = |x: U512| {
        let (q, r) = x.div_rem(one);
        let half = U512::from(E18 / 2);
        let up = r > half || (r == half && q.bit(0));
        q + U512::from(up as u8)
    };
    let share = round(U512::from(elapsed) * one * one / U512::from(duration));
    // `amount` has 18 decimals after the first product and none after rounding.
    let vested = round(round(U512::from(amount) * one * share));
    U256::checked_from_limbs_slice(vested.as_limbs())
        .ok_or_else(|| Error::corrupt("vested amount overflows"))
}

fn address_key(addr: &[u8]) -> Vec<u8> {
    store_key(STORE, &[&[0x01], addr])
}

/// Reads and writes the `acc` store.
pub struct Accounts;

impl Accounts {
    pub fn has(store: &dyn KvRead, addr: &[u8]) -> Result<bool> {
        Ok(has(store, &address_key(addr))?)
    }

    pub fn get(store: &dyn KvRead, addr: &[u8]) -> Result<Option<Account>> {
        store.get(&address_key(addr))?.map(|bytes| Account::decode(&bytes)).transpose()
    }

    pub fn set(store: &mut dyn KvWrite, addr: &[u8], account: &Account) -> Result<()> {
        store.set(&address_key(addr), &account.encode())?;
        let number = account.base().account_number.to_be_bytes();
        store.set(&store_key(STORE, &[b"accountNumber", &number]), addr)?;
        Ok(())
    }

    /// Creates the account kind that Nibiru gives every new address.
    pub fn create(store: &mut dyn KvWrite, addr: &[u8]) -> Result<Account> {
        let account = Account::Eth(EthAccount {
            base_account: Some(Self::numbered(store, addr)?),
            code_hash: EMPTY_CODE_HASH.to_string(),
        });
        Self::set(store, addr, &account)?;
        Ok(account)
    }

    /// The address of module `name`, creating its account on first use.
    pub fn ensure_module(
        store: &mut dyn KvWrite,
        name: &str,
        permissions: &[&str],
    ) -> Result<[u8; 20]> {
        let addr = module_address(name);
        match Self::get(store, &addr)? {
            Some(Account::Module(_)) => {}
            Some(_) => return Err(Error::corrupt("account is not a module account")),
            None => {
                let account = Account::Module(ModuleAccount {
                    base_account: Some(Self::numbered(store, &addr)?),
                    name: name.to_string(),
                    permissions: permissions.iter().map(|p| p.to_string()).collect(),
                });
                Self::set(store, &addr, &account)?;
            }
        }
        Ok(addr)
    }

    fn numbered(store: &mut dyn KvWrite, addr: &[u8]) -> Result<BaseAccount> {
        let key = store_key(STORE, &[NUMBER_COUNTER]);
        let number = match store.get(&key)? {
            Some(b) => UInt64Value::decode(b.as_slice()).map_err(Error::corrupt)?.value,
            None => 0,
        };
        let next = number.checked_add(1).ok_or_else(|| Error::corrupt("account counter"))?;
        store.set(&key, &UInt64Value { value: next }.encode_to_vec())?;
        Ok(BaseAccount {
            address: bech32_address(addr),
            account_number: number,
            ..Default::default()
        })
    }
}
