//! What a validator must have on disk before it acts: the consensus log and
//! the last thing it signed. Both use the files of the Go node.

mod error;
mod record;
mod remote;
mod signer;
#[cfg(test)]
mod test_locks;
mod wal;

pub use error::{Error, Result};
pub use record::{Entry, Message, Record};
pub use remote::RemoteSigner;
pub use signer::FileSigner;
pub use wal::{repair, Reader, Wal};
