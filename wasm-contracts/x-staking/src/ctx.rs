use nibiru_std::cw::{Coin, Env, Storage, Timestamp, Uint128};

use crate::error::{ContractError, ContractResult};
use crate::msg::{Effect, Hook};
use crate::types::Pool;

/// One call: its block, its storage and the effects the host will apply.
pub struct Ctx<'a> {
    pub storage: &'a mut dyn Storage,
    pub height: i64,
    pub time: Timestamp,
    pub bond_denom: String,
    pub effects: Vec<Effect>,
}

impl<'a> Ctx<'a> {
    pub fn new(
        storage: &'a mut dyn Storage,
        env: &Env,
        bond_denom: String,
    ) -> Self {
        Self {
            storage,
            height: env.block.height as i64,
            time: env.block.time,
            bond_denom,
            effects: vec![],
        }
    }

    pub fn coin(&self, amount: Uint128) -> Coin {
        Coin {
            denom: self.bond_denom.clone(),
            amount,
        }
    }

    pub fn require_bond_denom(&self, coin: &Coin) -> ContractResult<()> {
        if coin.denom != self.bond_denom {
            return Err(ContractError::InvalidRequest(format!(
                "invalid coin denomination: got {}, expected {}",
                coin.denom, self.bond_denom
            )));
        }
        Ok(())
    }

    pub fn hook(&mut self, hook: Hook) {
        self.effects.push(Effect::Hook(hook));
    }

    /// Moves coins into `to`. Go also makes the call, and emits its bank
    /// events, for a zero amount.
    pub fn move_pool(&mut self, to: Pool, amount: Uint128) {
        let amount = self.coin(amount);
        self.effects.push(Effect::MovePool { to, amount });
    }

    pub fn burn(&mut self, pool: Pool, amount: Uint128) {
        if !amount.is_zero() {
            let amount = self.coin(amount);
            self.effects.push(Effect::Burn { pool, amount });
        }
    }

    pub fn event(&mut self, kind: &str, attributes: &[(&str, String)]) {
        self.effects.push(Effect::Event {
            kind: kind.to_string(),
            attributes: attributes
                .iter()
                .map(|(key, value)| (key.to_string(), value.clone()))
                .collect(),
        });
    }
}
