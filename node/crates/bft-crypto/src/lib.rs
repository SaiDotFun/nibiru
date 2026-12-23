//! Ed25519 node keys and the authenticated, encrypted connection between
//! peers, compatible with `bft/crypto/ed25519` and `bft/p2p/conn`.

pub mod framing;
mod key;
mod secret;

pub use key::{NodeKey, PrivateKey, PublicKey};
pub use secret::SecretConnection;
