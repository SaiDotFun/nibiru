//! Checks for Ethereum transactions, in the order of
//! `evmante.NewAnteHandlerEvm`.

use nibiru_node_fees::{
    charge_gas, check_min_evm_gas_price, effective_gas_price, evm_priority, sdk,
    Accounts, Bank, Result, TxGas, BASE_FEE_WEI, U256,
};
use nibiru_node_store::Overlay;
use nibiru_node_tx::{EthAddress, EthTx};
use nibiru_node_types::{Event, KvRead, KvWrite};
use sha2::{Digest, Sha256};

use crate::keys::eth_address_text;
use crate::mempool::MAX_PENDING_TXS_PER_SENDER;
use crate::sudo::{sudo_contract, zero_gas_actors};
use crate::{Admitted, AnteCtx, EvmMempool, Mode, Outcome};

/// Checks a transaction that already passed `MsgEthereumTx::validate`, and in
/// a block also takes its fee and nonce. Outside blocks nothing is written.
///
/// `block_tx_index` counts the block's Ethereum transactions before this one.
/// A failure costs the intrinsic gas.
pub fn check_evm_tx(
    ctx: &AnteCtx,
    bank: &dyn Bank,
    store: &mut dyn KvWrite,
    mempool: &EvmMempool,
    tx: &EthTx,
    block_tx_index: u64,
) -> Outcome {
    let result = if ctx.mode == Mode::Deliver {
        run(ctx, bank, store, mempool, tx, block_tx_index)
    } else {
        run(
            ctx,
            bank,
            &mut Overlay::new(&*store),
            mempool,
            tx,
            block_tx_index,
        )
    };
    match result {
        Ok(admitted) => Outcome {
            gas: TxGas::finite(tx.gas_limit),
            result: Ok(admitted),
        },
        Err(e) => Outcome {
            gas: TxGas::spent(intrinsic_gas(tx)),
            result: Err(e),
        },
    }
}

fn run(
    ctx: &AnteCtx,
    bank: &dyn Bank,
    store: &mut dyn KvWrite,
    mempool: &EvmMempool,
    tx: &EthTx,
    block_tx_index: u64,
) -> Result<Admitted> {
    let sender = tx.sender(U256::from(eth_chain_id(&ctx.block.chain_id)))?;
    crate::reject_quarantined(ctx.block, &sender)?;
    let tx_key = || Sha256::digest(ctx.tx_bytes).into();
    if ctx.mode == Mode::Check {
        mempool.check_new(&tx_key(), &sender, tx.nonce)?;
    }

    let zero_gas = is_zero_gas(store, tx.to.as_ref())?;
    let intrinsic = intrinsic_gas(tx);
    // A recheck skips this and meets the limit again when it pays the fee.
    if ctx.mode != Mode::Recheck && tx.gas_limit < intrinsic {
        return Err(sdk::internal(format!(
            "out of gas: provided msg.Gas ({}) for the tx gas limit is less than intrinsic gas \
             cost ({intrinsic}).",
            tx.gas_limit
        )));
    }
    let price =
        effective_gas_price(tx.gas_fee_cap, tx.gas_tip_cap, BASE_FEE_WEI);
    if ctx.mode != Mode::Deliver && !zero_gas {
        check_min_evm_gas_price(ctx.min_gas_prices, price)?;
    }
    let block_limit = ctx.block_gas_limit();
    if tx.gas_limit > block_limit {
        return Err(sdk::out_of_gas(format!(
            "tx gas ({}) exceeds block gas limit ({block_limit})",
            tx.gas_limit
        )));
    }

    let gas = U256::from(tx.gas_limit);
    let balance = bank.wei_balance(store, &sender)?;
    if !zero_gas {
        // The most the transaction can cost, not what it will pay.
        let cost = tx
            .gas_fee_cap
            .checked_mul(gas)
            .and_then(|fee| fee.checked_add(tx.value));
        if cost.is_none_or(|cost| balance < cost) {
            let cost = cost.map_or("over 256 bits".into(), |c| c.to_string());
            return Err(sdk::insufficient_funds(format!(
                "sender balance < tx cost ({balance} < {cost})"
            )));
        }
    }
    if balance < tx.value {
        return Err(sdk::insufficient_funds(format!(
            "failed to transfer {} wei ( balance={balance} ) from address {} using the EVM block \
             context transfer function",
            tx.value,
            eth_address_text(&sender)
        )));
    }

    let mut admitted = Admitted {
        zero_gas,
        ..Default::default()
    };
    if ctx.mode != Mode::Recheck && !zero_gas {
        admitted.priority = evm_priority(tx.gas_fee_cap, tx.gas_tip_cap);
    }
    if !zero_gas {
        if tx.gas_limit < intrinsic {
            return Err(sdk::out_of_gas(format!(
                "failed to verify the fees: gas limit too low: {} (gas limit) < {intrinsic} \
                 (intrinsic gas)",
                tx.gas_limit
            )));
        }
        // Can exceed the cost checked above when the cap is below the base fee.
        let fee = price
            .checked_mul(gas)
            .ok_or_else(|| sdk::internal("transaction fee is over 256 bits"))?;
        admitted.events =
            charge_gas(bank, store, &sender, fee).map_err(|e| {
                e.context("failed to deduct transaction costs from user balance")
            })?;
        admitted.events.push(event(
            "tx",
            [
                ("fee", fee.to_string()),
                ("fee_payer", nibiru_node_fees::bech32_address(&sender)),
                ("fee_payer_evm", eth_address_text(&sender)),
            ],
        ));
    }

    let account = Accounts::get(store, &sender)?;
    let state_nonce = account.as_ref().map_or(0, |a| a.base().sequence);
    match ctx.mode {
        Mode::Recheck => {
            mempool.check_recheck(&tx_key(), &sender, state_nonce, tx.nonce)?
        }
        Mode::Deliver if tx.nonce != state_nonce => {
            return Err(sdk::internal(format!(
                "invalid nonce; got {}, expected {state_nonce}",
                tx.nonce
            )));
        }
        Mode::Deliver => {
            let mut account = match account {
                Some(account) => account,
                None => Accounts::create(store, &sender)?,
            };
            account.base_mut().sequence = state_nonce + 1;
            Accounts::set(store, &sender, &account)?;
        }
        Mode::Check | Mode::Simulate if tx.nonce < state_nonce => {
            return Err(sdk::internal(format!(
                "invalid nonce; got {}, expected {state_nonce} or higher",
                tx.nonce
            )));
        }
        Mode::Check | Mode::Simulate
            if tx.nonce - state_nonce >= MAX_PENDING_TXS_PER_SENDER =>
        {
            return Err(sdk::internal(format!(
                "future nonce gap too large; got {}, state nonce {state_nonce}, max gap {}",
                tx.nonce,
                MAX_PENDING_TXS_PER_SENDER - 1
            )));
        }
        Mode::Check | Mode::Simulate => {}
    }

    admitted.events.push(event(
        "pending_ethereum_tx",
        [
            ("eth_hash", format!("0x{}", hex::encode(tx.hash))),
            ("index", block_tx_index.to_string()),
        ],
    ));
    Ok(admitted)
}

fn event<const N: usize>(kind: &str, attributes: [(&str, String); N]) -> Event {
    Event {
        kind: kind.into(),
        attributes: attributes.into_iter().map(|(k, v)| (k.into(), v)).collect(),
    }
}

fn is_zero_gas(store: &dyn KvRead, to: Option<&EthAddress>) -> Result<bool> {
    let Some(to) = to else { return Ok(false) };
    Ok(zero_gas_actors(store, sudo_contract(store)?.as_deref())?
        .always_zero_gas_contracts
        .iter()
        .any(|text| {
            let digits = text
                .strip_prefix("0x")
                .or(text.strip_prefix("0X"))
                .unwrap_or(text);
            hex::decode(digits).is_ok_and(|address| address == to)
        }))
}

/// The gas an Ethereum transaction costs before it runs any code. Go asks for
/// the rules of a chain before the merge, so init code has no price per word.
pub fn intrinsic_gas(tx: &EthTx) -> u64 {
    let zeros = tx.data.iter().filter(|b| **b == 0).count() as u64;
    let len = tx.data.len() as u64;
    let create = if tx.to.is_none() { 32_000 } else { 0 };
    let slots: usize = tx.access_list.iter().map(|(_, keys)| keys.len()).sum();
    21_000
        + create
        + 4 * zeros
        + 16 * (len - zeros)
        + 2_400 * tx.access_list.len() as u64
        + 1_900 * slots as u64
}

/// The EIP-155 chain ID of a Cosmos chain ID.
pub fn eth_chain_id(chain_id: &str) -> u64 {
    match chain_id {
        "cataclysm-1" => 6900,
        "nibiru-testnet-1" => 7210,
        "nibiru-testnet-2" => 6911,
        "nibiru-testnet-3" => 6912,
        "nibiru-devnet-1" => 6920,
        "nibiru-devnet-2" => 6921,
        "nibiru-devnet-3" => 6922,
        "nibiru-localnet-1" => 6931,
        "nibiru-localnet-2" => 6932,
        "nibiru-localnet-3" => 6933,
        _ => 6930,
    }
}
