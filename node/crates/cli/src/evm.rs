//! `tx evm` and `query evm`.

use std::path::Path;

use anyhow::{anyhow, bail, ensure, Context as _, Result};
use clap::Subcommand;
use nibiru_node_fees::{bech32_address, validate_denom};
use nibiru_node_tx::U256;
use serde::Serialize;
use serde_json::Value;
use sha3::{Digest, Keccak256};

use crate::bank::coin_json;
use crate::coin::parse_coin;
use crate::context::{print_json, to_json};
use crate::io::Io;
use crate::output::{go_json, go_json_indent, object};
use crate::proto_json::{any_from_json, eth_address};
use crate::pubkey::parse_address;
use crate::query::QueryFlags;
use crate::tx::{TxContext, TxFlags};

const CONTRACT_BYTES: usize = 32;

#[derive(Subcommand)]
pub enum EvmTx {
    /// Create a fungible token mapping between a bank coin and erc20 contract
    CreateFuntoken {
        /// The bank denom to create a fungible token from
        #[arg(long, default_value = "")]
        bank_denom: String,
        /// The ERC20 address to create a fungible token from
        #[arg(long, default_value = "")]
        erc20: String,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Convert bank [coin] to its erc20 representation and send it to an EVM address or registered Wasm contract
    ConvertCoinToEvm {
        to: String,
        coin: String,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Convert ERC20 tokens to their bank coin representation and send to the [to_address] account
    ConvertEvmToCoin {
        erc20: String,
        amount: String,
        to: String,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Register an EVM alias for a Wasm contract
    RegisterWasmAlias {
        contract: String,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
}

#[derive(Subcommand)]
pub enum EvmQuery {
    /// Query evm fungible token mapping
    Funtoken {
        coin_or_erc20: String,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Query account by its hex address or bech32
    Account {
        address: String,
        /// Skip the query and only return addresses
        #[arg(long)]
        offline: bool,
        #[command(flatten)]
        query: QueryFlags,
    },
    /// Query a token balance across Bank and EVM representations
    Balance {
        address: String,
        token: String,
        #[command(flatten)]
        query: QueryFlags,
    },
}

/// An address with the mixed case of EIP-55.
pub fn checksummed(address: &[u8; 20]) -> String {
    let digits = hex::encode(address);
    let hash = Keccak256::digest(&digits);
    let cased = digits.char_indices().map(|(i, c)| {
        let nibble = hash[i / 2] >> (4 * (1 - i % 2)) & 0xf;
        if nibble >= 8 { c.to_ascii_uppercase() } else { c }
    });
    "0x".chars().chain(cased).collect()
}

/// An account, or a contract, written either way.
fn any_address(text: &str) -> Result<Vec<u8>> {
    eth_address(text)
        .map(Vec::from)
        .or_else(|_| parse_address(text))
        .ok()
        .filter(|a| matches!(a.len(), 20 | CONTRACT_BYTES))
        .context("invalid EVM or Nibiru address")
}

pub fn run_tx(command: EvmTx, home: &Path, io: &mut Io) -> Result<()> {
    let (mut context, name, fields) = match command {
        EvmTx::CreateFuntoken { bank_denom, erc20, tx } => {
            let context = TxContext::new(*tx, home, io)?;
            let source = match (&*bank_denom, &*erc20) {
                (denom, "") if !denom.is_empty() => {
                    validate_denom(denom).map_err(|e| anyhow!(e))?;
                    ("from_bank_denom", go_json(denom))
                }
                ("", erc20) if !erc20.is_empty() => {
                    ("from_erc20", go_json(&checksummed(&eth_address(erc20)?)))
                }
                _ => bail!("exactly one of the flags --bank-denom or --erc20 must be specified"),
            };
            (context, "MsgCreateFunToken", vec![source])
        }
        EvmTx::ConvertCoinToEvm { to, coin, tx } => {
            let context = TxContext::new(*tx, home, io)?;
            let coin = parse_coin(&coin)?;
            let address = any_address(&to)?;
            let to = match <[u8; 20]>::try_from(&*address) {
                Ok(address) => {
                    ensure!(
                        address != [0; 20],
                        "error in MsgConvertCoinToEvm: empty to_eth_addr"
                    );
                    ("to_eth_addr", go_json(&checksummed(&address)))
                }
                Err(_) => ("to_wasm_addr", go_json(&bech32_address(&address))),
            };
            (context, "MsgConvertCoinToEvm", vec![to, ("bank_coin", coin_json(&coin))])
        }
        EvmTx::ConvertEvmToCoin { erc20, amount, to, tx } => {
            let context = TxContext::new(*tx, home, io)?;
            let erc20 = eth_address(&erc20).context("invalid ERC20 contract address")?;
            let number = amount
                .parse::<U256>()
                .ok()
                .filter(|_| amount.bytes().all(|b| b.is_ascii_digit()))
                .with_context(|| format!("invalid amount: {amount}"))?;
            ensure!(!number.is_zero(), "invalid amount: {amount}");
            parse_address(&to).context("invalid recipient address")?;
            let fields = vec![
                ("to_addr", go_json(&to)),
                ("erc20_addr", go_json(&checksummed(&erc20))),
                ("amount", go_json(&number.to_string())),
            ];
            (context, "MsgConvertEvmToCoin", fields)
        }
        EvmTx::RegisterWasmAlias { contract, tx } => {
            let context = TxContext::new(*tx, home, io)?;
            let is_contract = parse_address(&contract).is_ok_and(|a| a.len() == CONTRACT_BYTES);
            ensure!(is_contract, "invalid Wasm contract address");
            (context, "MsgRegisterWasm20Alias", vec![("wasm_addr", go_json(&contract))])
        }
    };
    let url = go_json(&format!("/eth.evm.v1.{name}"));
    let mut message = vec![("@type", url), ("sender", go_json(&context.sender()))];
    message.extend(fields);
    context.run(vec![any_from_json(&object(&message))?], io)
}

#[derive(Default, Serialize)]
struct Balance {
    addr_evm: Value,
    addr_bech32: Value,
    balance_wei: Value,
    erc20_addr: Value,
    erc20_symbol: Value,
    erc20_balance_human: Value,
    erc20_decimals: Value,
    erc20_name: Value,
    erc20_balance_base: Value,
    bank_symbol: Value,
    bank_balance_human: Value,
    bank_decimals: Value,
    bank_coin_denom: Value,
    bank_balance_base: Value,
}

pub fn run_query(command: EvmQuery, home: &Path, io: &mut Io) -> Result<()> {
    let path = |method: &str| format!("/eth.evm.v1.Query/{method}");
    match command {
        EvmQuery::Funtoken { coin_or_erc20, query } => {
            let request = object(&[("token", go_json(&coin_or_erc20))]);
            query.print(&path("FunTokenMapping"), &request, home, io)
        }
        EvmQuery::Account { address, offline, query } => {
            let bytes = eth_address(&address).map(Vec::from).or_else(|_| parse_address(&address))?;
            if offline {
                let eth = <[u8; 20]>::try_from(&*bytes).map(|a| checksummed(&a));
                let account = object(&[
                    ("bech32_address", go_json(&bech32_address(&bytes))),
                    ("eth_address", go_json(&eth.unwrap_or_default())),
                ]);
                let name = "eth.evm.v1.QueryEthAccountResponse";
                let json = to_json(name, &crate::proto_json::from_json(name, &account)?)?;
                return print_json(&json, &query.format(home)?, io);
            }
            let request = object(&[("address", go_json(&address))]);
            query.print(&path("EthAccount"), &request, home, io).context("query EVM account")
        }
        EvmQuery::Balance { address, token, query } => {
            let (client, height) = query.connect(home)?;
            let get = |method: &str, fields: &[(&str, String)]| {
                let (name, bytes) = client.query_json(&path(method), &object(fields), height)?;
                Ok::<Value, anyhow::Error>(serde_json::from_str(&to_json(&name, &bytes)?)?)
            };
            let address = ("address", go_json(&address));
            let mut account = get("EthAccount", std::slice::from_ref(&address))?;
            let mut found = get("Balance", &[address, ("token", go_json(&token))])?;
            let mut out = Balance {
                addr_evm: account["eth_address"].take(),
                addr_bech32: account["bech32_address"].take(),
                balance_wei: found["balance_wei"].take(),
                ..Default::default()
            };
            if let Value::Object(mut bank) = found["bank"].take() {
                let mut take = |key: &str| bank.remove(key).unwrap_or_default();
                out.bank_coin_denom = take("coin_denom");
                out.bank_balance_base = take("balance_base");
                out.bank_balance_human = take("balance_human");
                out.bank_symbol = take("symbol");
                out.bank_decimals = take("decimals");
            }
            if let Value::Object(mut erc20) = found["erc20"].take() {
                out.erc20_addr = erc20.remove("address").unwrap_or_default();
                out.erc20_decimals = erc20.remove("decimals").unwrap_or_default();
                let mut take =
                    |key: &str| erc20.remove(key).filter(|v| v != "").unwrap_or_default();
                out.erc20_symbol = take("symbol");
                out.erc20_balance_human = take("balance_human");
                out.erc20_name = take("name");
                out.erc20_balance_base = take("balance_base");
            }
            Ok(writeln!(io.out, "{}", go_json_indent(&out, "  "))?)
        }
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn an_address_has_the_case_of_eip_55() {
        for want in
            ["0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"]
        {
            assert_eq!(super::checksummed(&crate::proto_json::eth_address(want).unwrap()), want);
        }
    }
}
