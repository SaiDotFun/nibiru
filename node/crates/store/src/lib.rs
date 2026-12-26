//! State storage for the Rust node: the key layout, a branchable overlay for
//! execution, views of a single store, the durable store on redb, and snapshots of
//! it for state sync.

pub mod key;
mod overlay;
mod scoped;
pub mod snapshot;
mod snapshot_dir;
mod store;
mod view;

pub use key::{split_store_key, store_key};
pub use overlay::{apply, Checkpoint, Overlay};
pub use scoped::Scoped;
pub use snapshot_dir::{
    ChunkReader, ChunkWriter, Metadata, Restore, Snapshot, Snapshots,
};
pub use store::FlatStore;
pub use view::View;

#[cfg(test)]
mod go_blocks_test;
#[cfg(any(test, feature = "testdisk"))]
pub mod testdisk;
#[cfg(any(test, feature = "testdisk"))]
pub mod testutil;
