//! `tx bank` and `query bank`.

use std::path::Path;

use anyhow::{ensure, Context as _, Result};
use clap::Subcommand;
use nibiru_node_fees::{bech32_address, Coin};
use nibiru_node_tx::U256;

use crate::coin::parse_coins;
use crate::io::Io;
use crate::output::{go_json, object};
use crate::proto_json::any_from_json;
use crate::pubkey::parse_address;
use crate::query::{PageFlags, QueryFlags};
use crate::tx::{TxContext, TxFlags};

#[derive(Subcommand)]
pub enum BankTx {
    /// Send funds from one account to another
    Send {
        from: String,
        to: String,
        amount: String,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Send funds from one account to two or more accounts
    MultiSend {
        from: String,
        /// The receivers, then the amount
        #[arg(required = true, num_args = 3..)]
        to_and_amount: Vec<String>,
        /// Send the equally split token amount to each address
        #[arg(long)]
        split: bool,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
}

#[derive(Subcommand)]
pub enum BankQuery {
    /// Query for account balances by address
    Balances {
        address: String,
        #[command(flatten)]
        denom: Denom,
        #[command(flatten)]
        page: PageFlags,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Query for account spendable balances by address
    SpendableBalances {
        address: String,
        #[command(flatten)]
        denom: Denom,
        #[command(flatten)]
        page: PageFlags,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Query the total supply of coins of the chain
    Total {
        #[command(flatten)]
        denom: Denom,
        #[command(flatten)]
        page: PageFlags,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Query the client metadata for coin denominations
    DenomMetadata {
        #[command(flatten)]
        denom: Denom,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Query for send enabled entries
    SendEnabled {
        denoms: Vec<String>,
        #[command(flatten)]
        page: PageFlags,
        #[command(flatten)]
        query: QueryFlags,
    },
}

#[derive(clap::Args)]
pub struct Denom {
    /// The specific denomination to query for
    #[arg(long, default_value = "")]
    denom: String,
}

/// The JSON of `sdk.Coins`.
pub fn coins_json(coins: &[Coin]) -> String {
    let coins: Vec<_> = coins.iter().map(coin_json).collect();
    format!("[{}]", coins.join(","))
}

pub fn coin_json(coin: &Coin) -> String {
    object(&[("denom", go_json(&coin.denom)), ("amount", go_json(&coin.amount.to_string()))])
}

pub fn run_tx(command: BankTx, home: &Path, io: &mut Io) -> Result<()> {
    match command {
        BankTx::Send { from, to, amount, mut tx } => {
            tx.from = from;
            let mut context = TxContext::new(*tx, home, io)?;
            let to = bech32_address(&parse_address(&to)?);
            let coins = parse_coins(&amount)?;
            ensure!(!coins.is_empty() && positive(&coins), ": invalid coins");
            let message = object(&[
                ("@type", go_json("/cosmos.bank.v1beta1.MsgSend")),
                ("from_address", go_json(&context.sender())),
                ("to_address", go_json(&to)),
                ("amount", coins_json(&coins)),
            ]);
            context.run(vec![any_from_json(&message)?], io)
        }
        BankTx::MultiSend { from, to_and_amount, split, mut tx } => {
            tx.from = from;
            let mut context = TxContext::new(*tx, home, io)?;
            let (amount, receivers) = to_and_amount.split_last().context("no amount")?;
            let coins = parse_coins(amount)?;
            ensure!(!coins.is_empty(), "must send positive amount");
            let count = U256::from(receivers.len());
            let each: Vec<Coin> = match split {
                true => coins.iter().map(|c| Coin::new(&*c.denom, c.amount / count)).collect(),
                false => coins,
            };
            ensure!(positive(&each), "the amount is too small to split: invalid coins");
            let total = each
                .iter()
                .map(|c| Some(Coin::new(&*c.denom, c.amount.checked_mul(count)?)))
                .collect::<Option<Vec<_>>>()
                .context("the total amount is too large")?;
            let part = |address: &str, coins: &[Coin]| {
                object(&[("address", go_json(address)), ("coins", coins_json(coins))])
            };
            let outputs = receivers
                .iter()
                .map(|to| Ok(part(&bech32_address(&parse_address(to)?), &each)))
                .collect::<Result<Vec<_>>>()?;
            let message = object(&[
                ("@type", go_json("/cosmos.bank.v1beta1.MsgMultiSend")),
                ("inputs", format!("[{}]", part(&context.sender(), &total))),
                ("outputs", format!("[{}]", outputs.join(","))),
            ]);
            context.run(vec![any_from_json(&message)?], io)
        }
    }
}

fn positive(coins: &[Coin]) -> bool {
    coins.iter().all(|c| !c.amount.is_zero())
}

pub fn run_query(command: BankQuery, home: &Path, io: &mut Io) -> Result<()> {
    let path = |method: &str| format!("/cosmos.bank.v1beta1.Query/{method}");
    match command {
        BankQuery::Balances { address, denom: Denom { denom }, page, query } => {
            let address = go_json(&bech32_address(&parse_address(&address)?));
            let page = page.json(false)?;
            if denom.is_empty() {
                let request = object(&[("address", address), ("pagination", page)]);
                return query.print(&path("AllBalances"), &request, home, io);
            }
            let request = object(&[("address", address), ("denom", go_json(&denom))]);
            query.print_field(&path("Balance"), &request, "balance", home, io)
        }
        BankQuery::SpendableBalances { address, denom: Denom { denom }, page, query } => {
            let address = go_json(&bech32_address(&parse_address(&address)?));
            let page = page.json(false)?;
            if denom.is_empty() {
                let request = object(&[("address", address), ("pagination", page)]);
                return query.print(&path("SpendableBalances"), &request, home, io);
            }
            let request = object(&[("address", address), ("denom", go_json(&denom))]);
            query.print(&path("SpendableBalanceByDenom"), &request, home, io)
        }
        BankQuery::Total { denom: Denom { denom }, page, query } => {
            let page = page.json(false)?;
            if denom.is_empty() {
                let request = object(&[("pagination", page)]);
                return query.print(&path("TotalSupply"), &request, home, io);
            }
            let request = object(&[("denom", go_json(&denom))]);
            query.print_field(&path("SupplyOf"), &request, "amount", home, io)
        }
        BankQuery::DenomMetadata { denom: Denom { denom }, query } => {
            if denom.is_empty() {
                return query.print(&path("DenomsMetadata"), "{}", home, io);
            }
            let request = object(&[("denom", go_json(&denom))]);
            query.print(&path("DenomMetadata"), &request, home, io)
        }
        BankQuery::SendEnabled { denoms, page, query } => {
            let request = object(&[("denoms", go_json(&denoms)), ("pagination", page.json(true)?)]);
            query.print(&path("SendEnabled"), &request, home, io)
        }
    }
}
