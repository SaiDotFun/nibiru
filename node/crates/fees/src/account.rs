//! The `acc` store: accounts by address, the number index and the counter.

use nibiru_node_types::{KvRead, KvWrite};
use nibiru_std::proto::cosmos::auth::v1beta1::{BaseAccount, ModuleAccount};
use prost::Message;
use prost_types::Any;
use sha2::{Digest, Sha256};

use crate::keys::{has, key};
use crate::{bech32_address, Error, Result};

const STORE: &str = "acc";
const NUMBER_COUNTER: &[u8] = b"globalAccountNumber";
const EMPTY_CODE_HASH: &str =
    "0xc5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470";

/// The module account that receives transaction fees.
pub const FEE_COLLECTOR: &str = "fee_collector";

/// `authtypes.NewModuleAddress`.
pub fn module_address(name: &str) -> [u8; 20] {
    Sha256::digest(name.as_bytes())[..20]
        .try_into()
        .expect("20 of 32 bytes")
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

const BASE: &str = "/cosmos.auth.v1beta1.BaseAccount";
const MODULE: &str = "/cosmos.auth.v1beta1.ModuleAccount";
const ETH: &str = "/eth.types.v1.EthAccount";

/// An account as the Go node stores it. Its codec knows no other kinds.
#[derive(Clone, Debug, PartialEq)]
pub enum Account {
    Base(BaseAccount),
    Module(ModuleAccount),
    Eth(EthAccount),
}

impl Account {
    fn decode(bytes: &[u8]) -> Result<Self> {
        let any = Any::decode(bytes).map_err(Error::corrupt)?;
        let value = &any.value[..];
        let account = match any.type_url.as_str() {
            BASE => Account::Base(
                BaseAccount::decode(value).map_err(Error::corrupt)?,
            ),
            MODULE => Account::Module(
                ModuleAccount::decode(value).map_err(Error::corrupt)?,
            ),
            ETH => {
                Account::Eth(EthAccount::decode(value).map_err(Error::corrupt)?)
            }
            url => return Err(Error::corrupt(format!("account type {url}"))),
        };
        match &account {
            Account::Module(ModuleAccount {
                base_account: None, ..
            })
            | Account::Eth(EthAccount {
                base_account: None, ..
            }) => Err(Error::corrupt("account without a base account")),
            _ => Ok(account),
        }
    }

    /// The form that records and query responses hold.
    pub(crate) fn to_any(&self) -> Any {
        let (url, value) = match self {
            Account::Base(a) => (BASE, a.encode_to_vec()),
            Account::Module(a) => (MODULE, a.encode_to_vec()),
            Account::Eth(a) => (ETH, a.encode_to_vec()),
        };
        Any {
            type_url: url.into(),
            value,
        }
    }

    pub fn base(&self) -> &BaseAccount {
        match self {
            Account::Base(a) => a,
            Account::Module(ModuleAccount { base_account, .. })
            | Account::Eth(EthAccount { base_account, .. }) => base_account
                .as_ref()
                .expect("decode and create set the base account"),
        }
    }

    /// The base account, for changes to the sequence or public key.
    pub fn base_mut(&mut self) -> &mut BaseAccount {
        match self {
            Account::Base(a) => a,
            Account::Module(ModuleAccount { base_account, .. })
            | Account::Eth(EthAccount { base_account, .. }) => {
                base_account.get_or_insert_with(Default::default)
            }
        }
    }
}

fn address_key(addr: &[u8]) -> Vec<u8> {
    key(STORE, &[&[0x01], addr])
}

/// Reads and writes the `acc` store.
pub struct Accounts;

impl Accounts {
    pub fn has(store: &dyn KvRead, addr: &[u8]) -> Result<bool> {
        Ok(has(store, &address_key(addr))?)
    }

    pub fn get(store: &dyn KvRead, addr: &[u8]) -> Result<Option<Account>> {
        store
            .get(&address_key(addr))?
            .map(|bytes| Account::decode(&bytes))
            .transpose()
    }

    pub fn set(
        store: &mut dyn KvWrite,
        addr: &[u8],
        account: &Account,
    ) -> Result<()> {
        store.set(&address_key(addr), &account.to_any().encode_to_vec())?;
        let number = account.base().account_number.to_be_bytes();
        store.set(&key(STORE, &[b"accountNumber", &number]), addr)?;
        Ok(())
    }

    /// Deletes the account and its number, as a self-destruct does.
    pub fn remove(store: &mut dyn KvWrite, addr: &[u8]) -> Result<()> {
        if let Some(account) = Self::get(store, addr)? {
            let number = account.base().account_number.to_be_bytes();
            store.delete(&address_key(addr))?;
            store.delete(&key(STORE, &[b"accountNumber", &number]))?;
        }
        Ok(())
    }

    /// Creates the account kind that Nibiru gives every new address.
    pub fn create(store: &mut dyn KvWrite, addr: &[u8]) -> Result<Account> {
        let account = Self::prepare(store, addr)?;
        Self::set(store, addr, &account)?;
        Ok(account)
    }

    /// `NewAccountWithAddress`: an account with the next number, which the
    /// caller still has to `set`.
    pub fn prepare(store: &mut dyn KvWrite, addr: &[u8]) -> Result<Account> {
        Ok(Account::Eth(EthAccount {
            base_account: Some(Self::numbered(store, addr)?),
            code_hash: EMPTY_CODE_HASH.to_string(),
        }))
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
            Some(_) => {
                return Err(Error::corrupt("account is not a module account"))
            }
            None => {
                let account = Account::Module(ModuleAccount {
                    base_account: Some(Self::numbered(store, &addr)?),
                    name: name.to_string(),
                    permissions: permissions
                        .iter()
                        .map(|p| p.to_string())
                        .collect(),
                });
                Self::set(store, &addr, &account)?;
            }
        }
        Ok(addr)
    }

    pub(crate) fn set_next_number(
        store: &mut dyn KvWrite,
        next: u64,
    ) -> Result<()> {
        let value = UInt64Value { value: next }.encode_to_vec();
        Ok(store.set(&key(STORE, &[NUMBER_COUNTER]), &value)?)
    }

    fn numbered(store: &mut dyn KvWrite, addr: &[u8]) -> Result<BaseAccount> {
        let key = key(STORE, &[NUMBER_COUNTER]);
        let number = match store.get(&key)? {
            Some(b) => {
                UInt64Value::decode(b.as_slice())
                    .map_err(Error::corrupt)?
                    .value
            }
            None => 0,
        };
        let next = number
            .checked_add(1)
            .ok_or_else(|| Error::corrupt("account counter"))?;
        Self::set_next_number(store, next)?;
        Ok(BaseAccount {
            address: bech32_address(addr),
            account_number: number,
            ..Default::default()
        })
    }
}
