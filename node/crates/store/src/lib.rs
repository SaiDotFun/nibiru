//! State storage for the Rust node: the key layout, a branchable overlay for
//! execution, and views of a single store.

pub mod key;
mod overlay;
mod scoped;

pub use key::{split_store_key, store_key};
pub use overlay::{apply, Checkpoint, Overlay};
pub use scoped::Scoped;

#[cfg(test)]
mod testutil;
