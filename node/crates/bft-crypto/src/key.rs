use std::fs::File;
use std::io::{Error, Result, Write};
use std::os::unix::fs::OpenOptionsExt;
use std::path::Path;

use base64::{prelude::BASE64_STANDARD, Engine};
use ed25519_consensus::{Signature, SigningKey, VerificationKey};
use nibiru_bft_proto::crypto::{public_key::Sum, PublicKey as ProtoKey};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

use crate::framing::invalid;

const PRIVATE_KEY_TYPE: &str = "tendermint/PrivKeyEd25519";

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub struct PublicKey(pub [u8; 32]);

impl PublicKey {
    /// First 20 bytes of the key's SHA-256. A node ID is this in lowercase hex.
    pub fn address(&self) -> [u8; 20] {
        let hash = Sha256::digest(self.0);
        std::array::from_fn(|i| hash[i])
    }

    /// Verifies by the ZIP-215 rules, like the Go nodes.
    pub fn verify(&self, msg: &[u8], signature: &[u8]) -> bool {
        let Ok(signature) = <[u8; 64]>::try_from(signature) else {
            return false;
        };
        VerificationKey::try_from(self.0).is_ok_and(|key| {
            key.verify(&Signature::from(signature), msg).is_ok()
        })
    }
}

impl From<&PublicKey> for ProtoKey {
    fn from(key: &PublicKey) -> Self {
        Self {
            sum: Some(Sum::Ed25519(key.0.to_vec().into())),
        }
    }
}

impl TryFrom<ProtoKey> for PublicKey {
    type Error = Error;

    /// Fails for any key type but Ed25519, the only one our validators use.
    fn try_from(key: ProtoKey) -> Result<Self> {
        let Some(Sum::Ed25519(bytes)) = key.sum else {
            return Err(invalid("expected an ed25519 public key"));
        };
        let bytes = bytes[..]
            .try_into()
            .map_err(|_| invalid("public key must be 32 bytes"))?;
        Ok(Self(bytes))
    }
}

#[derive(Clone)]
pub struct PrivateKey(SigningKey);

impl PrivateKey {
    pub fn generate() -> Self {
        Self(SigningKey::new(rand::rngs::OsRng))
    }

    pub fn from_seed(seed: [u8; 32]) -> Self {
        Self(seed.into())
    }

    pub fn public(&self) -> PublicKey {
        PublicKey(self.0.verification_key().to_bytes())
    }

    pub fn sign(&self, msg: &[u8]) -> [u8; 64] {
        self.0.sign(msg).to_bytes()
    }
}

/// The key that identifies a node to its peers, stored in `node_key.json`.
pub struct NodeKey(pub PrivateKey);

#[derive(Serialize, Deserialize)]
struct NodeKeyFile {
    priv_key: TypedKey,
}

#[derive(Serialize, Deserialize)]
struct TypedKey {
    #[serde(rename = "type")]
    kind: String,
    value: String,
}

impl NodeKey {
    pub fn load(path: &Path) -> Result<Self> {
        let file: NodeKeyFile =
            serde_json::from_slice(&std::fs::read(path)?).map_err(invalid)?;
        if file.priv_key.kind != PRIVATE_KEY_TYPE {
            return Err(invalid(format!(
                "unknown key type {}",
                file.priv_key.kind
            )));
        }
        // Go stores the 32-byte seed followed by the public key.
        let bytes = BASE64_STANDARD
            .decode(file.priv_key.value)
            .map_err(invalid)?;
        let bytes: [u8; 64] = bytes
            .try_into()
            .map_err(|_| invalid("node key must be 64 bytes"))?;
        let key = PrivateKey::from_seed(std::array::from_fn(|i| bytes[i]));
        if key.public().0 != bytes[32..] {
            return Err(invalid("public key does not match the private key"));
        }
        Ok(Self(key))
    }

    /// Writes the file, readable by its owner only. Never replaces a key.
    pub fn save(&self, path: &Path) -> Result<()> {
        let bytes = [self.0 .0.to_bytes(), self.0.public().0].concat();
        let file = NodeKeyFile {
            priv_key: TypedKey {
                kind: PRIVATE_KEY_TYPE.into(),
                value: BASE64_STANDARD.encode(bytes),
            },
        };
        let mut out = std::fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .mode(0o600)
            .open(path)?;
        out.write_all(&serde_json::to_vec(&file)?)?;
        out.sync_all()?;
        // Else a power cut can take the name of the file, and the node starts
        // with another ID. The parent of a bare name is empty.
        let dir = path.parent().filter(|dir| !dir.as_os_str().is_empty());
        File::open(dir.unwrap_or(Path::new(".")))?.sync_all()
    }

    pub fn load_or_generate(path: &Path) -> Result<Self> {
        if path.exists() {
            return Self::load(path);
        }
        let key = Self(PrivateKey::generate());
        key.save(path)?;
        Ok(key)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn node_key_file_round_trips() {
        let path = std::env::temp_dir()
            .join(format!("node_key_{}.json", std::process::id()));
        let _ = std::fs::remove_file(&path);
        let made = NodeKey::load_or_generate(&path).unwrap();
        let read = NodeKey::load_or_generate(&path).unwrap();
        assert!(made.save(&path).is_err());
        std::fs::remove_file(&path).unwrap();
        assert_eq!(made.0.public(), read.0.public());
        assert!(read.0.public().verify(b"m", &made.0.sign(b"m")));
        assert!(!read.0.public().verify(b"n", &made.0.sign(b"m")));
        assert!(!read.0.public().verify(b"m", b"short"));
    }

    #[test]
    fn converts_only_ed25519_keys() {
        let key = PrivateKey::generate().public();
        assert_eq!(PublicKey::try_from(ProtoKey::from(&key)).unwrap(), key);
        for sum in [
            None,
            Some(Sum::Secp256k1(vec![2; 33].into())),
            Some(Sum::Ed25519(vec![1; 31].into())),
        ] {
            assert!(PublicKey::try_from(ProtoKey { sum }).is_err());
        }
    }
}
