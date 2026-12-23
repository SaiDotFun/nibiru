//! Accounts, balances and fees over the key layout of the Go node.
//!
//! Every function takes the whole flat key space (`escaped(store) | key`), so
//! its writes land on whatever branch the caller passes. An error means the
//! caller discards that branch: writes made before the error are not undone.

mod account;
mod bank;
mod coin;
mod error;
mod fee;
mod gas;
mod genesis;
mod keys;
mod module;

pub use account::{
    module_address, Account, Accounts, EthAccount, FEE_COLLECTOR,
};
pub use bank::{take_wei_block_delta, Bank, NativeBank, WEI_PER_UNIBI};
pub use coin::{
    coins_to_string, validate_coins, validate_denom, Coin, DENOM_UNIBI,
};
pub use error::{sdk, Error, Result};
pub use fee::*;
pub use gas::{GasKv, TxGas};
pub use genesis::{init_auth, init_bank};
pub use keys::{bech32_address, parse_bech32_address};
pub use module::{
    check_recipient, check_send_enabled, paginate, AuthModule, BankModule,
    PageRequest, MSG_MULTI_SEND, MSG_SEND,
};
pub use ruint::aliases::U256;

#[cfg(test)]
mod testutil;
