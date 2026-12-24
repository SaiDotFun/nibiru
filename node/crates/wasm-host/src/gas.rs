//! x/wasm's contract prices, and what a contract's iterator costs.

use nibiru_node_types::{self as types, GasMeter};

use crate::error::{Error, Result};
use crate::keys;
use crate::wire::{Attribute, Event, Reply};

/// VM gas points per SDK gas point.
pub const MULTIPLIER: u64 = 140_000_000;
const INSTANCE_COST: u64 = 60_000;
const COMPILE_COST_PER_BYTE: u64 = 3;
const ATTRIBUTE_COST: u64 = 10;
const CUSTOM_EVENT_COST: u64 = 20;
const FREE_ATTRIBUTE_BYTES: u64 = 100;

const READ_COST_PER_BYTE: u64 = 3;
const ITER_NEXT_COST: u64 = 30;

pub(crate) fn exhausted(gas: &dyn GasMeter) -> bool {
    gas.limit() != u64::MAX && gas.used() >= gas.limit()
}

/// Converts SDK gas to VM gas with the Go node's overflow check.
pub(crate) fn to_vm(sdk_gas: u64) -> Result<u64> {
    let gas = sdk_gas.wrapping_mul(MULTIPLIER);
    if gas < sdk_gas {
        return Err(Error::Panic("gas overflow in ToWasmVMGas".into()));
    }
    Ok(gas)
}

pub(crate) fn vm_limit(gas: &dyn GasMeter) -> Result<u64> {
    if exhausted(gas) {
        return Ok(0);
    }
    if gas.limit() == u64::MAX {
        return Ok(u64::MAX);
    }
    to_vm(gas.limit() - gas.used())
}

/// Charges the gas a contract used inside the VM. Reaching the limit exactly
/// also counts as running out.
pub(crate) fn consume_vm(gas: &mut dyn GasMeter, vm_gas: u64) -> Result<()> {
    gas.consume(vm_gas / MULTIPLIER)?;
    if exhausted(gas) {
        return Err(Error::OutOfGas);
    }
    Ok(())
}

pub(crate) fn uncompress(len: usize) -> u64 {
    len as u64 * 15 / 100
}

pub(crate) fn compile(len: usize) -> u64 {
    len as u64 * COMPILE_COST_PER_BYTE
}

pub(crate) fn instance(pinned: bool) -> u64 {
    if pinned {
        0
    } else {
        INSTANCE_COST
    }
}

pub(crate) fn events(attributes: &[Attribute], events: &[Event]) -> u64 {
    let mut free = FREE_ATTRIBUTE_BYTES;
    let mut attribute_cost = |attributes: &[Attribute]| {
        let bytes: u64 = attributes
            .iter()
            .map(|a| (a.key.len() + a.value.len()) as u64)
            .sum();
        let paid = bytes.saturating_sub(free);
        free = free.saturating_sub(bytes);
        paid + ATTRIBUTE_COST * attributes.len() as u64
    };
    let own = attribute_cost(attributes);
    events.iter().fold(own, |gas, event| {
        gas + CUSTOM_EVENT_COST
            + event.kind.len() as u64
            + attribute_cost(&event.attributes)
    })
}

/// A reply always counts as pinned, so only its events cost gas.
pub(crate) fn reply(reply: &Reply) -> u64 {
    let Some(ok) = &reply.result.ok else { return 0 };
    let kinds: u64 = ok.events.iter().map(|e| e.kind.len() as u64).sum();
    let attributes: Vec<Attribute> = ok
        .events
        .iter()
        .flat_map(|e| e.attributes.iter().cloned())
        .collect();
    kinds + events(&attributes, &[])
}

/// The price of moving an iterator, given the row it is on, as in the SDK.
pub(crate) fn seek(
    gas: &mut dyn GasMeter,
    row: Option<(u64, u64)>,
) -> types::Result<()> {
    if let Some((key, value)) = row {
        gas.consume(READ_COST_PER_BYTE * key)?;
        gas.consume(READ_COST_PER_BYTE * value)?;
    }
    gas.consume(ITER_NEXT_COST)
}

/// Lengths of a record of the `wasm` store. The store name is free.
pub(crate) fn row_size(key: &[u8], value: &[u8]) -> (u64, u64) {
    let store = keys::STORE.len() + 2;
    ((key.len() - store) as u64, value.len() as u64)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::gojson::Fresh;

    #[test]
    fn the_free_tier_spans_all_attributes_of_a_response() {
        let attribute = |n: usize| Attribute {
            key: "k".repeat(n),
            value: "".into(),
        };
        let event = Event {
            kind: "ev".into(),
            attributes: Fresh(vec![attribute(50)]),
        };
        assert_eq!(events(&[attribute(60)], &[]), 10);
        assert_eq!(events(&[attribute(60)], &[event]), 10 + 20 + 2 + 10 + 10);
    }
}
