//! Finding peers, compatible with `bft/p2p/pex`: an address book kept in Go's
//! file format, and the reactor that trades addresses with peers and dials
//! new ones.

mod book;
mod reactor;

pub use book::{AddError, AddrBook};
pub use reactor::{Pex, PexConfig, PEX_CHANNEL};
