//! Fee amounts, fee payment and EVM gas refunds.

use nibiru_node_types::{Event, KvWrite};
use ruint::aliases::U256;

use crate::{
    coins_to_string, module_address, sdk, validate_coins, validate_denom,
    Accounts, Bank, Coin, Error, Result, DENOM_UNIBI, FEE_COLLECTOR,
    WEI_PER_UNIBI,
};

/// The constant EIP-1559 base fee: 1 micronibi per gas, in wei.
pub const BASE_FEE_WEI: U256 = WEI_PER_UNIBI;

/// A node operator's lowest accepted price per gas, with 18 decimals.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct MinGasPrice {
    pub denom: String,
    pub price_e18: U256,
}

const E18: U256 = U256::from_limbs([1_000_000_000_000_000_000, 0, 0, 0]);

/// Checks a Cosmos fee against the operator's prices. Any one denom suffices.
pub fn check_min_gas_prices(
    prices: &[MinGasPrice],
    fee: &[Coin],
    gas: u64,
) -> Result<()> {
    if prices.iter().all(|p| p.price_e18.is_zero()) {
        return Ok(());
    }
    let required = prices
        .iter()
        .map(|p| {
            let amount =
                p.price_e18.checked_mul(U256::from(gas)).ok_or_else(|| {
                    sdk::insufficient_fee("minimum gas price overflow")
                })?;
            Ok(Coin::new(p.denom.clone(), amount.div_ceil(E18)))
        })
        .collect::<Result<Vec<_>>>()?;
    for paid in fee {
        // Go panics here. Only a recheck can get this far with a bad denom.
        validate_denom(&paid.denom).map_err(sdk::panicked)?;
        if required.iter().any(|r| {
            r.denom == paid.denom
                && !r.amount.is_zero()
                && paid.amount >= r.amount
        }) {
            return Ok(());
        }
    }
    Err(sdk::insufficient_fee(format!(
        "insufficient fees; got: {} required: {}",
        coins_to_string(fee),
        coins_to_string(&required)
    )))
}

/// The mempool priority of a Cosmos transaction: its lowest price per gas.
/// `gas` must not be zero unless the fee is empty.
pub fn cosmos_priority(fee: &[Coin], gas: u64) -> i64 {
    let mut priority = 0;
    for coin in fee {
        let price =
            i64::try_from(coin.amount / U256::from(gas)).unwrap_or(i64::MAX);
        if priority == 0 || price < priority {
            priority = price;
        }
    }
    priority
}

/// Moves a Cosmos fee from `payer` to the fee collector.
pub fn deduct_fee(
    bank: &dyn Bank,
    store: &mut dyn KvWrite,
    payer: &[u8],
    fee: &[Coin],
) -> Result<Vec<Event>> {
    let payer_text = crate::bech32_address(payer);
    if Accounts::get(store, payer)?.is_none() {
        return Err(sdk::unknown_address(format!(
            "fee payer address: {payer_text} does not exist"
        )));
    }
    let mut events = vec![];
    if fee.iter().any(|c| !c.amount.is_zero()) {
        validate_coins(fee).map_err(|_| {
            sdk::insufficient_fee(format!(
                "invalid fee amount: {}",
                coins_to_string(fee)
            ))
        })?;
        let collector = Accounts::ensure_module(store, FEE_COLLECTOR, &[])?;
        events =
            bank.send(store, payer, &collector, fee)
                .map_err(|e| match e {
                    // A Go panic, such as an overflow, is not caught here.
                    Error::Abci { code: 111222, .. } => e,
                    Error::Abci { log, .. } => sdk::insufficient_funds(log),
                    node => node,
                })?;
    }
    events.push(Event {
        kind: "tx".into(),
        attributes: vec![
            ("fee".into(), coins_to_string(fee)),
            ("fee_payer".into(), payer_text),
        ],
    });
    Ok(events)
}

/// The price per gas an EVM transaction pays: `min(base + tip, cap)`, but at
/// least the base fee. For legacy transactions cap and tip are the gas price.
/// Unlike Ethereum, a cap below the base fee is raised to it, not rejected.
pub fn effective_gas_price(
    fee_cap: U256,
    tip_cap: U256,
    base_fee: U256,
) -> U256 {
    base_fee.max(fee_cap.min(tip_cap.saturating_add(base_fee)))
}

/// The mempool priority of an EVM transaction. Go passes the base fee in
/// micronibi here although prices are in wei, so the base counts as 1 wei.
pub fn evm_priority(fee_cap: U256, tip_cap: U256) -> i64 {
    let price = effective_gas_price(fee_cap, tip_cap, U256::from(1));
    i64::try_from(price / U256::from(1_000_000)).unwrap_or(i64::MAX)
}

/// Checks an EVM transaction's price against the operator's NIBI price.
pub fn check_min_evm_gas_price(
    prices: &[MinGasPrice],
    price_wei: U256,
) -> Result<()> {
    let min = prices
        .iter()
        .find(|p| p.denom == DENOM_UNIBI)
        .map_or(U256::ZERO, |p| p.price_e18);
    if min.is_zero() {
        return Ok(());
    }
    let min = min.max(E18);
    let price = price_wei / WEI_PER_UNIBI;
    if price.checked_mul(E18).is_some_and(|p| p < min) {
        let decimal = |x: U256| {
            let (whole, rest) = x.div_rem(E18);
            format!("{whole}.{:0>18}", rest.to_string())
        };
        return Err(sdk::insufficient_fee(format!(
            "provided gas price < minimum local gas price ({price}.{:0>18} < {}). Please \
             increase the priority tip (for EIP-1559 txs) or the gas prices (for access list or \
             legacy txs)",
            0,
            decimal(min)
        )));
    }
    Ok(())
}

/// Takes the full EVM gas cost up front. `refund_gas` returns the rest.
pub fn charge_gas(
    bank: &dyn Bank,
    store: &mut dyn KvWrite,
    payer: &[u8],
    wei: U256,
) -> Result<Vec<Event>> {
    let mut events = bank.sub_wei(store, payer, wei)?;
    events.extend(bank.add_wei(store, &module_address(FEE_COLLECTOR), wei)?);
    Ok(events)
}

/// Returns the cost of `leftover_gas` from the fee collector to `payer`. Skip
/// it for zero-gas transactions, which paid nothing.
pub fn refund_gas(
    bank: &dyn Bank,
    store: &mut dyn KvWrite,
    payer: &[u8],
    leftover_gas: u64,
    price_wei: U256,
) -> Result<Vec<Event>> {
    let collector = module_address(FEE_COLLECTOR);
    let wei = price_wei
        .checked_mul(U256::from(leftover_gas))
        .ok_or_else(|| sdk::internal("gas refund overflow"))?;
    if bank.wei_balance(store, &collector)? < wei {
        return Err(sdk::insufficient_funds(format!(
            "fee collector account failed to refund: refund=\"{wei} wei\" (attonibi), leftover \
             gas=\"{leftover_gas}\""
        )));
    }
    let mut events = bank.sub_wei(store, &collector, wei)?;
    events.extend(bank.add_wei(store, payer, wei)?);
    Ok(events)
}

#[cfg(test)]
mod tests {
    use nibiru_node_types::MemStore;

    use super::*;
    use crate::NativeBank;

    fn n(x: u64) -> U256 {
        U256::from(x)
    }

    #[test]
    fn minimum_prices_round_up_and_accept_any_denom() {
        let price = |denom: &str, e18: u64| MinGasPrice {
            denom: denom.into(),
            price_e18: n(e18),
        };
        let prices = [
            price("ueth", 2_000_000_000_000_000_000),
            price("unibi", 25_000_000_000_000_001),
        ];
        let check = |d: &str, a: u64| {
            check_min_gas_prices(&prices, &[Coin::new(d, n(a))], 1000)
        };
        assert!(check("unibi", 25).is_err());
        assert!(check("unibi", 26).is_ok());
        assert!(check("ueth", 2000).is_ok());
        assert!(check("other", 9999).is_err());
        assert!(check_min_gas_prices(&[price("unibi", 0)], &[], 1000).is_ok());
    }

    #[test]
    fn effective_price_never_falls_below_the_base_fee() {
        assert_eq!(effective_gas_price(n(5), n(5), n(10)), n(10));
        assert_eq!(effective_gas_price(n(30), n(5), n(10)), n(15));
        assert_eq!(effective_gas_price(n(12), n(5), n(10)), n(12));
        assert_eq!(evm_priority(n(7_000_000), n(7_000_000)), 7);
        assert_eq!(evm_priority(U256::MAX, U256::MAX), i64::MAX);
    }

    #[test]
    fn refunds_return_only_what_was_charged() {
        let (bank, mut s, payer) = (NativeBank, MemStore::default(), [7; 20]);
        bank.add_wei(&mut s, &payer, BASE_FEE_WEI * n(100)).unwrap();
        assert!(charge_gas(
            &bank,
            &mut s.clone(),
            &payer,
            BASE_FEE_WEI * n(101)
        )
        .is_err());
        charge_gas(&bank, &mut s, &payer, BASE_FEE_WEI * n(100)).unwrap();
        assert!(refund_gas(&bank, &mut s.clone(), &payer, 101, BASE_FEE_WEI)
            .is_err());
        refund_gas(&bank, &mut s, &payer, 40, BASE_FEE_WEI).unwrap();
        assert_eq!(bank.wei_balance(&s, &payer).unwrap(), BASE_FEE_WEI * n(40));
    }
}
