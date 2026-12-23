#![cfg_attr(feature = "backtraces", feature(error_generic_member_access))]
#![cfg_attr(feature = "backtraces", feature(provide_any))]

extern crate alloc;
extern crate self as nibiru_std;

pub mod cw;
#[cfg(feature = "ext-raw")]
pub mod ext_raw;
#[cfg(not(target_arch = "wasm32"))]
pub mod crypto;

#[cfg(feature = "contract")]
pub mod address;
#[cfg(feature = "contract")]
pub mod errors;
#[cfg(feature = "contract")]
pub mod events;
#[cfg(feature = "contract")]
pub mod legacy_dec;
#[cfg(feature = "contract")]
pub mod math;
#[cfg(feature = "contract")]
pub mod proto;
#[cfg(feature = "contract")]
pub mod storage_txn;
#[cfg(feature = "contract")]
pub mod sudo;
#[cfg(feature = "contract")]
pub mod tutil;
#[cfg(feature = "contract")]
pub mod wasm;
#[cfg(feature = "contract")]
pub mod xcontract;

#[cfg(feature = "contract")]
pub const VERSION_COSMOS_SDK: &str = "v0.47.5";
#[cfg(feature = "contract")]
pub const VERSION_NIBIRU: &str = "9e9701e5b0f9d6a550d06454e6ad2a4cba1859aa";

#[cfg(feature = "contract")]
pub mod cw_state;
#[cfg(feature = "contract")]
pub mod cw2;
#[cfg(feature = "contract")]
pub mod cw_utils;
#[cfg(any(feature = "contract", test))]
pub mod cw_schema;

#[cfg(all(feature = "testing", not(target_arch = "wasm32")))]
pub mod multi_test;

#[cfg(feature = "contract")]
pub mod ownable;

#[cfg(feature = "contract")]
pub use nibiru_std_derive::addr;
