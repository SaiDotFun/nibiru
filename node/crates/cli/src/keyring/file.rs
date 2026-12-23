//! A directory with one encrypted file per entry, as the Go library
//! `99designs/keyring` writes it: a compact JWE whose key comes from a password.

use std::fs::{self, OpenOptions, Permissions};
use std::io::{ErrorKind, Write};
use std::os::unix::fs::{OpenOptionsExt, PermissionsExt};
use std::path::{Path, PathBuf};
use std::time::{SystemTime, UNIX_EPOCH};

use aes_gcm::aead::{Aead, Payload};
use aes_gcm::{Aes256Gcm, KeyInit};
use aes_kw::KekAes128;
use anyhow::{anyhow, bail, ensure, Context, Result};
use base64::prelude::{Engine, BASE64_STANDARD, BASE64_URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use serde_json::json;
use sha2::Sha256;

use crate::io::{random, Io};

const ALGORITHM: &str = "PBES2-HS256+A128KW";
const ENCRYPTION: &str = "A256GCM";
const ROUNDS: u32 = 8192;
/// Go refuses to spend more time than this on a file.
const MAX_ROUNDS: u32 = 1_300_000;
const ATTEMPTS: usize = 3;

pub struct FileStore {
    dir: PathBuf,
    /// Absent until the user has typed it.
    password: Option<String>,
}

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Item {
    key: String,
    data: String,
    #[serde(default)]
    label: String,
    #[serde(default)]
    description: String,
    #[serde(default)]
    keychain_not_trust_application: bool,
    #[serde(default)]
    keychain_not_synchronizable: bool,
}

#[derive(Deserialize)]
struct Header {
    alg: String,
    enc: String,
    p2c: u32,
    p2s: String,
}

impl FileStore {
    /// Asks for the password when it is first needed, unless one is given.
    pub fn new(dir: PathBuf, password: Option<String>) -> Self {
        Self { dir, password }
    }

    fn path(&self, key: &str) -> PathBuf {
        self.dir.join(key.replace('%', "%25").replace('/', "%2F"))
    }

    pub fn keys(&self) -> Result<Vec<String>> {
        let entries = match fs::read_dir(&self.dir) {
            Err(e) if e.kind() == ErrorKind::NotFound => return Ok(vec![]),
            entries => entries.with_context(|| self.dir.display().to_string())?,
        };
        let mut keys = vec![];
        for entry in entries {
            let name = entry?.file_name().to_string_lossy().into_owned();
            keys.push(name.replace("%2F", "/").replace("%25", "%"));
        }
        Ok(keys)
    }

    pub fn get(&mut self, key: &str, io: &mut Io) -> Result<Option<Vec<u8>>> {
        let path = self.path(key);
        let token = match fs::read_to_string(&path) {
            Err(e) if e.kind() == ErrorKind::NotFound => return Ok(None),
            token => token.with_context(|| path.display().to_string())?,
        };
        let payload = decrypt(&token, self.unlock(io)?)?;
        let item: Item = serde_json::from_slice(&payload)?;
        Ok(Some(BASE64_STANDARD.decode(item.data)?))
    }

    pub fn set(&mut self, key: &str, data: &[u8], io: &mut Io) -> Result<()> {
        let item = Item {
            key: key.into(),
            data: BASE64_STANDARD.encode(data),
            label: String::new(),
            description: String::new(),
            keychain_not_trust_application: false,
            keychain_not_synchronizable: false,
        };
        self.create_dir()?;
        let token = encrypt(&serde_json::to_vec(&item)?, self.unlock(io)?)?;
        // A crash must not leave half a key, so the file appears in one step.
        let name = format!(".new-{}", hex::encode(random::<8>()?));
        let new = self.dir.join(name);
        let written = write_new(&new, token.as_bytes(), 0o600)
            .and_then(|()| fs::rename(&new, self.path(key)));
        if written.is_err() {
            let _ = fs::remove_file(&new);
        }
        written.with_context(|| self.path(key).display().to_string())
    }

    pub fn remove(&mut self, key: &str) -> Result<()> {
        let path = self.path(key);
        fs::remove_file(&path).with_context(|| path.display().to_string())
    }

    fn create_dir(&self) -> Result<()> {
        if !self.dir.exists() {
            fs::create_dir_all(&self.dir)
                .and_then(|()| fs::set_permissions(&self.dir, Permissions::from_mode(0o700)))
                .with_context(|| self.dir.display().to_string())?;
        }
        Ok(())
    }

    fn unlock(&mut self, io: &mut Io) -> Result<&str> {
        if self.password.is_none() {
            self.password = Some(self.ask_password(io)?);
        }
        Ok(self.password.as_deref().expect("just set"))
    }

    /// `keyhash` tells a wrong password from a damaged file. The first use of a
    /// keyring creates it.
    fn ask_password(&self, io: &mut Io) -> Result<String> {
        let path = self.dir.join("keyhash");
        let hash = match fs::read_to_string(&path) {
            Err(e) if e.kind() == ErrorKind::NotFound => None,
            hash => Some(hash.with_context(|| format!("failed to read {}", path.display()))?),
        };
        for attempt in 1..=ATTEMPTS {
            let prompt = format!("Enter keyring passphrase (attempt {attempt}/{ATTEMPTS}):");
            let password = match io.password(&prompt) {
                Ok(password) => password,
                Err(e) => {
                    writeln!(io.err, "{e}")?;
                    continue;
                }
            };
            if let Some(hash) = &hash {
                if bcrypt::verify(&password, hash).unwrap_or(false) {
                    return Ok(password);
                }
                writeln!(io.err, "incorrect passphrase")?;
                continue;
            }
            match io.password("Re-enter keyring passphrase:") {
                Ok(again) if again == password => {}
                Ok(_) => {
                    writeln!(io.err, "passphrase do not match")?;
                    continue;
                }
                Err(e) => {
                    writeln!(io.err, "{e}")?;
                    continue;
                }
            }
            let hash = bcrypt::hash_with_salt(&password, 10, random::<16>()?)?;
            self.create_dir()?;
            write_new(&path, hash.format_for_version(bcrypt::Version::TwoA).as_bytes(), 0o555)
                .with_context(|| path.display().to_string())?;
            return Ok(password);
        }
        bail!("too many failed passphrase attempts")
    }
}

fn write_new(path: &Path, bytes: &[u8], mode: u32) -> std::io::Result<()> {
    let mut file = OpenOptions::new().write(true).create_new(true).mode(mode).open(path)?;
    file.write_all(bytes)?;
    file.sync_all()
}

/// The key that wraps the content key.
fn wrapping_key(password: &str, salt: &[u8], rounds: u32) -> KekAes128 {
    let salt = [ALGORITHM.as_bytes(), &[0], salt].concat();
    let mut key = [0; 16];
    pbkdf2::pbkdf2_hmac::<Sha256>(password.as_bytes(), &salt, rounds, &mut key);
    KekAes128::from(key)
}

fn encrypt(payload: &[u8], password: &str) -> Result<String> {
    let encode = |bytes: &[u8]| BASE64_URL_SAFE_NO_PAD.encode(bytes);
    let (salt, key, nonce) = (random::<12>()?, random::<32>()?, random::<12>()?);
    let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default().as_secs();
    let header = json!({
        "alg": ALGORITHM,
        // Nothing reads it. Go writes a date here.
        "created": now.to_string(),
        "enc": ENCRYPTION,
        "p2c": ROUNDS,
        "p2s": encode(&salt),
    });
    let header = encode(header.to_string().as_bytes());
    let wrapped = wrapping_key(password, &salt, ROUNDS)
        .wrap_vec(&key)
        .map_err(|e| anyhow!("cannot wrap the key: {e}"))?;
    let sealed = Aes256Gcm::new(&key.into())
        .encrypt(&nonce.into(), Payload { msg: payload, aad: header.as_bytes() })
        .map_err(|_| anyhow!("encryption failed"))?;
    let (text, tag) = sealed.split_at(sealed.len() - 16);
    let parts = [header, encode(&wrapped), encode(&nonce), encode(text), encode(tag)];
    Ok(parts.join("."))
}

fn decrypt(token: &str, password: &str) -> Result<Vec<u8>> {
    let parts: Vec<&str> = token.trim().split('.').collect();
    let [header, wrapped, nonce, text, tag] = parts[..] else {
        bail!("keyring file is not a JWE");
    };
    let decode = |part: &str| BASE64_URL_SAFE_NO_PAD.decode(part).context("invalid keyring file");
    let Header { alg, enc, p2c, p2s } = serde_json::from_slice(&decode(header)?)?;
    ensure!(alg == ALGORITHM && enc == ENCRYPTION, "unsupported encryption {alg} with {enc}");
    ensure!((1..=MAX_ROUNDS).contains(&p2c), "refusing {p2c} rounds of key derivation");
    let key = wrapping_key(password, &decode(&p2s)?, p2c)
        .unwrap_vec(&decode(wrapped)?)
        .map_err(|_| anyhow!("aes.KeyUnwrap(): integrity check failed."))?;
    let nonce: [u8; 12] = decode(nonce)?.try_into().map_err(|_| anyhow!("invalid nonce"))?;
    let sealed = [decode(text)?, decode(tag)?].concat();
    Aes256Gcm::new_from_slice(&key)
        .map_err(|_| anyhow!("invalid content key"))?
        .decrypt(&nonce.into(), Payload { msg: &sealed, aad: header.as_bytes() })
        .map_err(|_| anyhow!("keyring file does not decrypt"))
}
