#![doc = include_str!("../README.md")]
// The logic is x-staking's own source. Only the modules that touch storage
// are written again here.
pub mod contract;
#[path = "../../x-staking/src/ctx.rs"]
pub mod ctx;
#[path = "../../x-staking/src/decimal.rs"]
pub mod decimal;
#[path = "../../x-staking/src/delegation.rs"]
pub mod delegation;
#[path = "../../x-staking/src/error.rs"]
pub mod error;
#[path = "../../x-staking/src/msg.rs"]
pub mod msg;
pub mod queues;
#[path = "../../x-staking/src/slash.rs"]
pub mod slash;
pub mod state;
#[path = "../../x-staking/src/time.rs"]
pub mod time;
#[path = "../../x-staking/src/types.rs"]
pub mod types;
#[path = "../../x-staking/src/validator.rs"]
pub mod validator;
pub mod valset;
