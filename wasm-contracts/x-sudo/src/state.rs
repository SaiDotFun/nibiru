use nibiru_std::cw_state::Item;

use crate::msg::{Sudoers, ZeroGasActors};

// These keys and JSON values are the raw read interface for host callers.
pub const SUDOERS: Item<Sudoers> = Item::new("sudoers");
pub const ZERO_GAS_ACTORS: Item<ZeroGasActors> = Item::new("zero_gas_actors");
pub const WASM_BLOCK_HOOKS_CONTRACT: Item<String> =
    Item::new("wasm_block_hooks_contract");

pub const ADAPTER: Item<String> = Item::new("adapter");
