use std::fs::{File, OpenOptions, TryLockError};
use std::io::{Read, Write};
use std::os::unix::fs::OpenOptionsExt;
use std::path::{Path, PathBuf};

use base64::{prelude::BASE64_STANDARD, Engine};
use ed25519_consensus::SigningKey;
use nibiru_bft::Signer;
use nibiru_bft_types::proto::{types as pb, Message, Timestamp};
use nibiru_bft_types::{Bytes, Proposal, PublicKey, Time, Vote, VoteType};
use serde::{Deserialize, Serialize};

use crate::error::{directory, sync_directory, write_atomic};
use crate::{Error, Result};

const PUBLIC_KEY_TYPE: &str = "tendermint/PubKeyEd25519";
const PRIVATE_KEY_TYPE: &str = "tendermint/PrivKeyEd25519";

const PROPOSE: i8 = 1;
const PREVOTE: i8 = 2;
const PRECOMMIT: i8 = 3;

/// Signs with a key from `priv_validator_key.json` and keeps the last
/// signature in `priv_validator_state.json`, so that it never signs two
/// different things for one height, round and step, even after a restart.
///
/// Locks the key file until it is dropped, so a second signer cannot open the
/// same file. Nothing prevents the use of a copy of the key, which must never
/// happen.
pub struct FileSigner {
    key: SigningKey,
    public_key: PublicKey,
    last: LastSigned,
    state_path: PathBuf,
    _locked: File,
    /// The state may not be on disk, so nothing more can be signed safely.
    failed: bool,
}

#[derive(Clone, Default)]
struct LastSigned {
    height: i64,
    round: i32,
    step: i8,
    signature: Option<Bytes>,
    sign_bytes: Option<Vec<u8>>,
}

#[derive(Serialize, Deserialize)]
struct TypedKey {
    #[serde(rename = "type")]
    kind: String,
    value: String,
}

#[derive(Serialize)]
struct KeyFile {
    address: String,
    pub_key: TypedKey,
    priv_key: TypedKey,
}

/// The other two fields follow from the private key.
#[derive(Deserialize)]
struct PrivateKeyFile {
    priv_key: TypedKey,
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct StateFile {
    height: String,
    round: i32,
    step: i8,
    #[serde(skip_serializing_if = "Option::is_none")]
    signature: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    signbytes: Option<String>,
}

impl FileSigner {
    /// Fails if either file is missing. A lost state file must not be replaced
    /// without checking what the key has signed.
    pub fn load(key_path: &Path, state_path: &Path) -> Result<Self> {
        // Before the state, which another signer might still change.
        let (key, locked) = read_key(key_path)?;
        let last = read_state(state_path)?;
        Ok(Self::new(key, locked, last, state_path))
    }

    /// Creates a new key and an empty state if there is no key file. Fails if
    /// that is not certain, or if the state belongs to a key that has signed.
    pub fn load_or_generate(key_path: &Path, state_path: &Path) -> Result<Self> {
        // Only one process at a time may find that there is no key.
        let _generating = lock(directory(key_path))?;
        if key_path.try_exists()? {
            return Self::load(key_path, state_path);
        }
        if state_path.try_exists()? {
            let height = read_state(state_path)?.height;
            if height > 0 {
                return Err(Error::BadFile {
                    path: key_path.to_owned(),
                    reason: format!(
                        "missing, but its key has signed at height {height}"
                    ),
                });
            }
        }
        let key = SigningKey::new(rand::rngs::OsRng);
        let last = LastSigned::default();
        // The state goes first. With the key alone, the next start would fail.
        last.save(state_path)?;
        let locked = write_key(key_path, &key)?;
        Ok(Self::new(key, locked, last, state_path))
    }

    fn new(
        key: SigningKey,
        locked: File,
        last: LastSigned,
        state_path: &Path,
    ) -> Self {
        Self {
            public_key: PublicKey(key.verification_key().to_bytes()),
            key,
            last,
            state_path: state_path.to_owned(),
            _locked: locked,
            failed: false,
        }
    }

    /// Returns the signature, and the timestamp to use instead if this repeats
    /// an earlier request at another time.
    fn sign(
        &mut self,
        (height, round, step): (i64, i32, i8),
        sign_bytes: Vec<u8>,
        earlier_time: fn(&[u8], &[u8]) -> Result<Option<Time>>,
    ) -> Result<(Bytes, Option<Time>)> {
        if self.failed {
            return Err(refused("the last signature could not be saved"));
        }
        let last = &self.last;
        let last_position = (last.height, last.round, last.step);
        if (height, round, step) < last_position {
            return Err(refused(format!(
                "height, round, step {:?} is before {last_position:?}",
                (height, round, step)
            )));
        }
        if (height, round, step) == last_position {
            let (Some(signed), Some(signature)) =
                (&last.sign_bytes, &last.signature)
            else {
                return Err(refused("the last signature is not in the state"));
            };
            if *signed == sign_bytes {
                return Ok((signature.clone(), None));
            }
            return match earlier_time(signed, &sign_bytes)? {
                Some(time) => Ok((signature.clone(), Some(time))),
                None => Err(refused("already signed something else")),
            };
        }

        let signature: Bytes =
            self.key.sign(&sign_bytes).to_bytes().to_vec().into();
        self.last = LastSigned {
            height,
            round,
            step,
            signature: Some(signature.clone()),
            sign_bytes: Some(sign_bytes),
        };
        if let Err(e) = self.last.save(&self.state_path) {
            self.failed = true;
            return Err(e);
        }
        Ok((signature, None))
    }
}

impl Signer for FileSigner {
    fn public_key(&mut self) -> nibiru_bft::Result<PublicKey> {
        Ok(self.public_key)
    }

    fn sign_vote(
        &mut self,
        chain_id: &str,
        vote: &mut Vote,
    ) -> nibiru_bft::Result<()> {
        if !vote.can_have_extension() && !vote.extension.is_empty() {
            return Err(refused("unexpected vote extension").into());
        }
        let step = match vote.vote_type {
            VoteType::Prevote => PREVOTE,
            VoteType::Precommit => PRECOMMIT,
        };
        let (signature, time) = self.sign(
            (vote.height, vote.round, step),
            vote.sign_bytes(chain_id),
            |last, new| {
                same_but_time(last, new, |v: &mut pb::CanonicalVote| {
                    &mut v.timestamp
                })
            },
        )?;
        vote.signature = signature;
        vote.timestamp = time.unwrap_or(vote.timestamp);
        // The application may give another extension after a restart, so this
        // is always signed again.
        vote.extension_signature = if vote.can_have_extension() {
            let data = vote.extension_sign_bytes(chain_id);
            self.key.sign(&data).to_bytes().to_vec().into()
        } else {
            Bytes::new()
        };
        Ok(())
    }

    fn sign_proposal(
        &mut self,
        chain_id: &str,
        proposal: &mut Proposal,
    ) -> nibiru_bft::Result<()> {
        let (signature, time) = self.sign(
            (proposal.height, proposal.round, PROPOSE),
            proposal.sign_bytes(chain_id),
            |last, new| {
                same_but_time(last, new, |p: &mut pb::CanonicalProposal| {
                    &mut p.timestamp
                })
            },
        )?;
        proposal.signature = signature;
        proposal.timestamp = time.unwrap_or(proposal.timestamp);
        Ok(())
    }
}

/// The time in `last` if the two differ in nothing else.
fn same_but_time<M: Message + Default + PartialEq>(
    last: &[u8],
    new: &[u8],
    timestamp: fn(&mut M) -> &mut Option<Timestamp>,
) -> Result<Option<Time>> {
    let decode = |data| {
        M::decode_length_delimited(data)
            .map_err(|e| refused(format!("cannot read the last vote: {e}")))
    };
    let (mut last, mut new) = (decode(last)?, decode(new)?);
    let time = timestamp(&mut last).take();
    timestamp(&mut new).take();
    if last != new {
        return Ok(None);
    }
    time.try_into()
        .map(Some)
        .map_err(|e| refused(format!("{e}")))
}

fn refused(reason: impl Into<String>) -> Error {
    Error::Refused(reason.into())
}

fn bad_file(path: &Path, reason: impl ToString) -> Error {
    Error::BadFile {
        path: path.to_owned(),
        reason: reason.to_string(),
    }
}

fn read(path: &Path) -> Result<Vec<u8>> {
    std::fs::read(path).map_err(|e| bad_file(path, e))
}

/// Opens a file or a directory, and locks it until the result is dropped.
fn lock(path: &Path) -> Result<File> {
    let file = File::open(path).map_err(|e| bad_file(path, e))?;
    lock_open(path, file)
}

fn lock_open(path: &Path, file: File) -> Result<File> {
    match file.try_lock() {
        Ok(()) => Ok(file),
        Err(TryLockError::WouldBlock) => {
            Err(bad_file(path, "another signer is using it"))
        }
        Err(TryLockError::Error(e)) => Err(bad_file(path, e)),
    }
}

fn read_key(path: &Path) -> Result<(SigningKey, File)> {
    let mut locked = lock(path)?;
    let mut data = Vec::new();
    locked
        .read_to_end(&mut data)
        .map_err(|e| bad_file(path, e))?;
    let file: PrivateKeyFile =
        serde_json::from_slice(&data).map_err(|e| bad_file(path, e))?;
    let key = file.priv_key;
    if key.kind != PRIVATE_KEY_TYPE {
        return Err(bad_file(path, format!("unknown key type {}", key.kind)));
    }
    // The 32-byte seed, then the public key. The error must not show either.
    let bytes = BASE64_STANDARD.decode(key.value).unwrap_or_default();
    let (Ok(seed), Some(public)) = (
        <[u8; 32]>::try_from(bytes.get(..32).unwrap_or(&[])),
        bytes.get(32..),
    ) else {
        return Err(bad_file(path, "private key is not 64 bytes of base64"));
    };
    let key = SigningKey::from(seed);
    if key.verification_key().to_bytes() != *public {
        return Err(bad_file(path, "public and private key do not match"));
    }
    Ok((key, locked))
}

/// Never replaces a key. Returns the locked file.
fn write_key(path: &Path, key: &SigningKey) -> Result<File> {
    let public = PublicKey(key.verification_key().to_bytes());
    let typed = |kind: &str, value: &[u8]| TypedKey {
        kind: kind.into(),
        value: BASE64_STANDARD.encode(value),
    };
    let file = KeyFile {
        address: hex::encode_upper(public.address()),
        pub_key: typed(PUBLIC_KEY_TYPE, &public.0),
        priv_key: typed(PRIVATE_KEY_TYPE, &[key.to_bytes(), public.0].concat()),
    };
    let data =
        serde_json::to_vec_pretty(&file).map_err(|e| bad_file(path, e))?;
    let out = OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(0o600)
        .open(path)?;
    let mut out = lock_open(path, out)?;
    out.write_all(&data)?;
    out.sync_all()?;
    sync_directory(path)?;
    Ok(out)
}

fn read_state(path: &Path) -> Result<LastSigned> {
    let file: StateFile =
        serde_json::from_slice(&read(path)?).map_err(|e| bad_file(path, e))?;
    let signature = file
        .signature
        .map(|s| BASE64_STANDARD.decode(s))
        .transpose()
        .map_err(|e| bad_file(path, e))?;
    let sign_bytes = file
        .signbytes
        .map(hex::decode)
        .transpose()
        .map_err(|e| bad_file(path, e))?;
    Ok(LastSigned {
        height: file.height.parse().map_err(|e| bad_file(path, e))?,
        round: file.round,
        step: file.step,
        signature: signature.map(Into::into),
        sign_bytes,
    })
}

impl LastSigned {
    fn save(&self, path: &Path) -> Result<()> {
        let file = StateFile {
            height: self.height.to_string(),
            round: self.round,
            step: self.step,
            signature: self
                .signature
                .as_ref()
                .map(|s| BASE64_STANDARD.encode(s)),
            signbytes: self.sign_bytes.as_ref().map(hex::encode_upper),
        };
        let data =
            serde_json::to_vec_pretty(&file).map_err(|e| bad_file(path, e))?;
        Ok(write_atomic(path, &data)?)
    }
}

#[cfg(test)]
#[path = "signer_test.rs"]
mod signer_test;
