//! The user's keys, in the formats of the Go client.
//!
//! Each key has two entries: `<name>.info` holds the record, and
//! `<hex address>.address` holds the name of the first one.

mod amino;
mod armor;
mod file;
pub mod hd;

use std::collections::BTreeMap;
use std::path::Path;

use anyhow::{anyhow, bail, ensure, Context, Result};
use nibiru_std::proto::cosmos::crypto::keyring::v1::{record, Record};
use prost::Message;
use prost_types::Any;

use crate::io::Io;
use crate::pubkey::{self, PrivateKey};
use file::FileStore;

pub struct Keyring {
    store: Store,
}

enum Store {
    File(FileStore),
    Memory(BTreeMap<String, Vec<u8>>),
}

impl Keyring {
    /// Creates nothing on disk until a key is written.
    pub fn open(backend: &str, dir: &Path) -> Result<Self> {
        let store = match backend {
            "memory" => Store::Memory(BTreeMap::new()),
            // The password of this backend is public. It is for test keys.
            "test" => Store::File(FileStore::new(dir.join("keyring-test"), Some("test".into()))),
            "file" => Store::File(FileStore::new(dir.join("keyring-file"), None)),
            "os" | "kwallet" | "pass" => bail!(
                "keyring backend {backend} is not supported by this client, \
                 use --keyring-backend file or test"
            ),
            _ => bail!("unknown keyring backend {backend}"),
        };
        Ok(Self { store })
    }

    fn get(&mut self, key: &str, io: &mut Io) -> Result<Option<Vec<u8>>> {
        let data = match &mut self.store {
            Store::File(files) => files.get(key, io)?,
            Store::Memory(map) => map.get(key).cloned(),
        };
        Ok(data.filter(|d| !d.is_empty()))
    }

    fn set(&mut self, key: &str, data: Vec<u8>, io: &mut Io) -> Result<()> {
        match &mut self.store {
            Store::File(files) => files.set(key, &data, io),
            Store::Memory(map) => {
                map.insert(key.into(), data);
                Ok(())
            }
        }
    }

    fn remove(&mut self, key: &str) -> Result<()> {
        match &mut self.store {
            Store::File(files) => files.remove(key),
            Store::Memory(map) => map.remove(key).map(drop).context("key not found"),
        }
    }

    /// The record called `name`, if there is one. Records of old versions are
    /// written back in the current format, as Go does.
    pub fn find(&mut self, name: &str, io: &mut Io) -> Result<Option<Record>> {
        let entry = info_entry(name);
        let Some(data) = self.get(&entry, io)? else { return Ok(None) };
        if let Some(record) = current_record(&data) {
            return Ok(Some(record));
        }
        let record = amino::legacy_record(&data).context("unable to unmarshal item.Data, err")?;
        self.set(&entry, record.encode_to_vec(), io)?;
        writeln!(io.out, "Successfully migrated key {entry}.")?;
        Ok(Some(record))
    }

    pub fn key(&mut self, name: &str, io: &mut Io) -> Result<Record> {
        self.find(name, io)?.ok_or_else(|| anyhow!("{}: key not found", info_entry(name)))
    }

    pub fn find_address(&mut self, address: &[u8], io: &mut Io) -> Result<Option<Record>> {
        match self.get(&address_entry(address), io)? {
            Some(name) => self.find(&String::from_utf8_lossy(&name), io),
            None => Ok(None),
        }
    }

    pub fn key_by_address(&mut self, address: &[u8], io: &mut Io) -> Result<Record> {
        self.find_address(address, io)?.ok_or_else(|| {
            let address = nibiru_node_fees::bech32_address(address);
            anyhow!("key with address {address} not found: key not found")
        })
    }

    /// All records by name. One that cannot be read is reported and skipped.
    pub fn list(&mut self, io: &mut Io) -> Result<Vec<Record>> {
        let mut names = match &self.store {
            Store::File(files) => files.keys()?,
            Store::Memory(map) => map.keys().cloned().collect(),
        };
        names.retain(|n| n.ends_with(".info"));
        names.sort();
        let mut records = vec![];
        for name in names {
            match self.find(&name, io) {
                Ok(record) => records.extend(record),
                Err(e) => {
                    writeln!(io.out, "migrate err for key {name}: {:?}", format!("{e:#}"))?;
                }
            }
        }
        Ok(records)
    }

    /// Refuses to replace a record.
    pub fn save(&mut self, record: &Record, io: &mut Io) -> Result<()> {
        let entry = info_entry(&record.name);
        ensure!(
            self.get(&entry, io)?.is_none(),
            "public key {entry} already exists in keybase"
        );
        let address = address(record)?;
        self.set(&entry, record.encode_to_vec(), io)?;
        self.set(&address_entry(&address), entry.into_bytes(), io)
    }

    pub fn save_private(&mut self, name: &str, key: &PrivateKey, io: &mut Io) -> Result<Record> {
        let item = record::Item::Local(record::Local { priv_key: Some(key.to_any()) });
        let record = new_record(name, key.public(), item);
        self.save(&record, io)?;
        Ok(record)
    }

    pub fn delete(&mut self, name: &str, io: &mut Io) -> Result<()> {
        let record = self.key(name, io)?;
        self.remove(&address_entry(&address(&record)?))?;
        self.remove(&info_entry(name))
    }

    /// Only for keys whose private part is here, as in Go. The key exists under
    /// at least one of the names at every moment.
    pub fn rename(&mut self, old: &str, new: &str, io: &mut Io) -> Result<()> {
        ensure!(
            self.find(new, io)?.is_none(),
            "rename failed: {new} already exists in the keyring"
        );
        let key = private_key(&self.key(old, io)?)?;
        self.save_private(new, &key, io)?;
        self.remove(&info_entry(old))
    }

    pub fn export(&mut self, name: &str, passphrase: &str, io: &mut Io) -> Result<String> {
        armor::encrypt(&private_key(&self.key(name, io)?)?, passphrase)
    }

    pub fn import(
        &mut self,
        name: &str,
        armor: &str,
        passphrase: &str,
        io: &mut Io,
    ) -> Result<()> {
        ensure!(self.find(name, io)?.is_none(), "cannot overwrite key: {name}");
        let key = armor::decrypt(armor, passphrase).context("failed to decrypt private key")?;
        self.save_private(name, &key, io).map(drop)
    }

    /// Signs with the key called `name`. Returns the signature and public key.
    pub fn sign(&mut self, name: &str, message: &[u8], io: &mut Io) -> Result<Vec<u8>> {
        let record = self.key(name, io)?;
        match record.item {
            Some(record::Item::Local(_)) => private_key(&record)?.sign(message),
            Some(record::Item::Ledger(_)) => bail!("Ledger devices are not supported"),
            _ => bail!("cannot sign with offline keys"),
        }
    }
}

/// Go also accepts the entry's own name for the key.
fn info_entry(name: &str) -> String {
    if name.ends_with(".info") { name.into() } else { format!("{name}.info") }
}

fn address_entry(address: &[u8]) -> String {
    format!("{}.address", hex::encode(address))
}

/// Bytes of the old format can also parse as protobuf, but not with a usable
/// key.
fn current_record(data: &[u8]) -> Option<Record> {
    let record = Record::decode(data).ok()?;
    let known = record.item.is_some() && address(&record).is_ok();
    known.then_some(record)
}

pub fn new_record(name: &str, key: Any, item: record::Item) -> Record {
    Record { name: name.into(), pub_key: Some(key), item: Some(item) }
}

pub fn public_key(record: &Record) -> Result<&Any> {
    record.pub_key.as_ref().context("the record has no public key")
}

pub fn address(record: &Record) -> Result<Vec<u8>> {
    pubkey::address(public_key(record)?)
}

pub fn private_key(record: &Record) -> Result<PrivateKey> {
    let Some(record::Item::Local(local)) = &record.item else {
        bail!("private key extraction works only for Local");
    };
    PrivateKey::from_any(local.priv_key.as_ref().context("private key is not available")?)
}

#[cfg(test)]
#[path = "../keyring_test.rs"]
mod tests;
