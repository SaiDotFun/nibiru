//! State storage for the Rust node: the key layout, a branchable overlay for
//! execution, views of a single store, and the durable store on redb.

pub mod key;
mod overlay;
mod scoped;
mod store;
mod view;

pub use key::{split_store_key, store_key};
pub use overlay::{apply, Checkpoint, Overlay};
pub use scoped::Scoped;
pub use store::FlatStore;
pub use view::View;

#[cfg(test)]
mod testutil;
#[cfg(test)]
mod testdisk;
