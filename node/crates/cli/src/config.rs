//! `config/client.toml` in the home directory: defaults for the flags.

use std::fs;
use std::io::ErrorKind;
use std::path::{Path, PathBuf};

use anyhow::{anyhow, bail, Context, Result};
use serde::Serialize;
use toml::{Table, Value};

use crate::io::{random, Io};
use crate::output::go_json_indent;

/// Each key with its default, in the order that `config` prints.
const KEYS: [(&str, &str); 6] = [
    ("chain-id", ""),
    ("keyring-backend", "os"),
    ("output", "text"),
    ("node", "tcp://localhost:26657"),
    ("broadcast-mode", "sync"),
    ("query-mode", "gql"),
];

pub struct ClientConfig {
    pub chain_id: String,
    pub keyring_backend: String,
    pub output: String,
    pub node: String,
    pub broadcast_mode: String,
}

pub fn home(flag: Option<PathBuf>) -> Result<PathBuf> {
    match flag {
        Some(home) => Ok(home),
        None => {
            let user = std::env::var_os("HOME").context("$HOME is not defined, use --home")?;
            Ok(Path::new(&user).join(".nibid"))
        }
    }
}

struct File {
    path: PathBuf,
    values: Table,
}

impl File {
    /// Creates the file when it is missing and repairs its query mode.
    fn load(home: &Path) -> Result<Self> {
        let path = home.join("config/client.toml");
        let mut values = match fs::read_to_string(&path) {
            Ok(text) => text.parse::<Table>().context("couldn't parse client config")?,
            Err(e) if e.kind() == ErrorKind::NotFound => {
                let values = KEYS.map(|(k, v)| (k.to_owned(), Value::from(v)));
                let file = Self { path, values: values.into_iter().collect() };
                file.write()?;
                return Ok(file);
            }
            Err(e) => return Err(anyhow!("couldn't read client config: {e}")),
        };
        let mode = values.get("query-mode").and_then(Value::as_str);
        let valid = mode.is_some_and(|m| check_query_mode(m).is_ok());
        if !valid {
            values.insert("query-mode".into(), "gql".into());
        }
        let file = Self { path, values };
        if !valid {
            // Reading must also work where the file cannot be written.
            let _ = file.write();
        }
        Ok(file)
    }

    fn get(&self, key: &str) -> Result<String> {
        let (_, default) = KEYS
            .iter()
            .find(|(k, _)| *k == key)
            .ok_or_else(|| anyhow!("unknown configuration key: {key:?}"))?;
        Ok(match self.values.get(key) {
            None => (*default).into(),
            Some(Value::String(text)) => text.clone(),
            Some(other) => other.to_string(),
        })
    }

    fn write(&self) -> Result<()> {
        let dir = self.path.parent().expect("it has a file name");
        let write = || -> Result<()> {
            fs::create_dir_all(dir)?;
            let new = dir.join(format!(".client.toml-{}", hex::encode(random::<4>()?)));
            fs::write(&new, toml::to_string(&self.values)?)?;
            Ok(fs::rename(&new, &self.path)?)
        };
        write().context("could not write client config to the file")
    }
}

fn check_query_mode(mode: &str) -> Result<()> {
    match mode {
        "gql" | "direct" => Ok(()),
        _ => bail!("invalid query mode {mode:?}: expected gql or direct"),
    }
}

pub fn load(home: &Path) -> Result<ClientConfig> {
    let file = File::load(home)?;
    Ok(ClientConfig {
        chain_id: file.get("chain-id")?,
        keyring_backend: file.get("keyring-backend")?,
        output: file.get("output")?,
        node: file.get("node")?,
        broadcast_mode: file.get("broadcast-mode")?,
    })
}

pub fn run(key: Option<String>, value: Option<String>, home: &Path, io: &mut Io) -> Result<()> {
    let mut file = File::load(home)?;
    match (key, value) {
        (None, _) => {
            #[derive(Serialize)]
            #[serde(rename_all = "kebab-case")]
            struct Output {
                chain_id: String,
                keyring_backend: String,
                output: String,
                node: String,
                broadcast_mode: String,
                query_mode: String,
            }
            let output = Output {
                chain_id: file.get("chain-id")?,
                keyring_backend: file.get("keyring-backend")?,
                output: file.get("output")?,
                node: file.get("node")?,
                broadcast_mode: file.get("broadcast-mode")?,
                query_mode: file.get("query-mode")?,
            };
            writeln!(io.out, "{}", go_json_indent(&output, "\t"))?;
        }
        (Some(key), None) => writeln!(io.out, "{}", file.get(&key)?)?,
        (Some(key), Some(value)) => {
            // For the error about an unknown key.
            file.get(&key)?;
            if key == "query-mode" {
                check_query_mode(&value)?;
            }
            file.values.insert(key, value.into());
            file.write()?;
        }
    }
    Ok(())
}
