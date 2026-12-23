//! `keys`: the commands that manage the keyring.

use std::fs;
use std::path::{Path, PathBuf};

use anyhow::{bail, ensure, Context as _, Result};
use bech32::primitives::decode::CheckedHrpstring;
use bech32::Bech32;
use clap::{Args, Subcommand};
use nibiru_std::proto::cosmos::crypto::keyring::v1::{record, Record};
use prost::Message;
use serde::Serialize;
use sha2::{Digest, Sha256};

use crate::io::{random, Io};
use crate::keyring::{self, hd, Keyring};
use crate::output::{go_json, json_to_yaml};
use crate::proto_json::any_from_json;
use crate::pubkey::{self, PrivateKey};
use crate::{config, evm};

#[derive(Args)]
pub struct KeysArgs {
    #[command(flatten)]
    keyring: KeyringFlags,
    /// Output format (text|json)
    #[arg(long, short, global = true)]
    output: Option<String>,
    #[command(subcommand)]
    command: KeysCommand,
}

#[derive(Args, Default)]
pub struct KeyringFlags {
    /// The client Keyring directory; if omitted, the default 'home' directory will be used
    #[arg(long, global = true)]
    pub keyring_dir: Option<PathBuf>,
    /// Select keyring's backend (file|test|memory)
    #[arg(long, global = true)]
    pub keyring_backend: Option<String>,
}

impl KeyringFlags {
    pub fn open(&self, home: &Path, default_backend: &str) -> Result<Keyring> {
        let dir = self.keyring_dir.as_deref().filter(|d| !d.as_os_str().is_empty());
        let backend = self.keyring_backend.as_deref().filter(|b| !b.is_empty());
        Keyring::open(backend.unwrap_or(default_backend), dir.unwrap_or(home))
    }
}

#[derive(Subcommand)]
enum KeysCommand {
    /// Compute the bip39 mnemonic for some input entropy
    Mnemonic {
        /// Prompt the user to supply their own entropy, instead of relying on the system
        #[arg(long)]
        unsafe_entropy: bool,
    },
    /// Add an encrypted private key (either newly generated or recovered), encrypt it, and save to <name> file
    Add(Box<AddArgs>),
    /// Export private keys
    Export {
        name: String,
        /// Export unarmored hex privkey. Requires --unsafe.
        #[arg(long)]
        unarmored_hex: bool,
        /// Enable unsafe operations
        #[arg(long = "unsafe")]
        allow_unsafe: bool,
    },
    /// Import private keys into the local keybase
    Import { name: String, keyfile: PathBuf },
    /// Import hex encoded private key into the local keybase
    ImportHex {
        name: String,
        hex: String,
        /// Private key signing algorithm kind
        #[arg(long, default_value = "secp256k1")]
        key_type: String,
    },
    /// List all keys
    List {
        /// List names only
        #[arg(long, short = 'n')]
        list_names: bool,
    },
    /// List all key types
    ListKeyTypes,
    /// Retrieve key information by name or address
    Show(ShowArgs),
    /// Delete the given keys
    Delete {
        #[arg(required = true)]
        names: Vec<String>,
        /// Skip confirmation prompt
        #[arg(long, short)]
        yes: bool,
        /// Deprecated, has no effect
        #[arg(long, short, hide = true)]
        force: bool,
    },
    /// Rename an existing key
    Rename {
        old_name: String,
        new_name: String,
        /// Skip confirmation prompt
        #[arg(long, short)]
        yes: bool,
    },
    /// Parse address from hex to bech32 and vice versa
    Parse { address: String },
    /// Migrate keys from amino to proto serialization format
    Migrate,
}

#[derive(Args)]
struct AddArgs {
    name: String,
    /// List of key names stored in keyring to construct a public legacy multisig key
    #[arg(long, value_delimiter = ',')]
    multisig: Vec<String>,
    /// K out of N required signatures. For use in conjunction with --multisig
    #[arg(long, default_value_t = 1)]
    multisig_threshold: i64,
    /// Keys passed to --multisig are taken in the order they're supplied
    #[arg(long)]
    nosort: bool,
    /// Parse a public key in JSON format and saves key info to <name> file
    #[arg(long, default_value = "")]
    pubkey: String,
    /// Interactively prompt user for BIP39 passphrase and mnemonic
    #[arg(long, short)]
    interactive: bool,
    /// Provide seed phrase to recover existing key instead of creating
    #[arg(long)]
    recover: bool,
    /// Don't print out seed phrase (if others are watching the terminal)
    #[arg(long)]
    no_backup: bool,
    /// Perform action, but don't add key to local keystore
    #[arg(long)]
    dry_run: bool,
    /// Manual HD Path derivation (overrides BIP44 config)
    #[arg(long, default_value = "")]
    hd_path: String,
    /// Coin type number for HD derivation
    #[arg(long, default_value_t = 118)]
    coin_type: u32,
    /// Account number for HD derivation
    #[arg(long, default_value_t = 0)]
    account: u32,
    /// Address index number for HD derivation
    #[arg(long, default_value_t = 0)]
    index: u32,
    /// Key signing algorithm to generate keys for
    #[arg(long, alias = "algo", default_value = "secp256k1")]
    key_type: String,
    /// Not supported by this client
    #[arg(long, hide = true)]
    ledger: bool,
}

#[derive(Args)]
struct ShowArgs {
    #[arg(required = true)]
    names: Vec<String>,
    /// The Bech32 prefix encoding for a key (acc|val|cons)
    #[arg(long, default_value = "acc")]
    bech: String,
    /// Output the address only (overrides --output)
    #[arg(long, short)]
    address: bool,
    /// Output the public key only (overrides --output)
    #[arg(long, short)]
    pubkey: bool,
    /// K out of N required signatures
    #[arg(long, default_value_t = 1)]
    multisig_threshold: i64,
}

#[derive(Serialize)]
struct KeyOutput {
    name: String,
    #[serde(rename = "type")]
    kind: &'static str,
    address: String,
    pubkey: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    mnemonic: String,
    /// Only `keys list` shows it.
    #[serde(skip_serializing_if = "String::is_empty")]
    evm_addr: String,
}

impl KeyOutput {
    fn new(record: &Record, prefix: &str) -> Result<Self> {
        let key = keyring::public_key(record)?;
        let descriptor = crate::proto_json::descriptor("google.protobuf.Any")?;
        let json = nibiru_node_grpc::to_json(&descriptor, &key.encode_to_vec());
        Ok(Self {
            name: record.name.clone(),
            kind: match record.item {
                Some(record::Item::Local(_)) => "local",
                Some(record::Item::Ledger(_)) => "ledger",
                Some(record::Item::Multi(_)) => "multi",
                Some(record::Item::Offline(_)) => "offline",
                None => bail!("unrecognized record type"),
            },
            address: pubkey::bech32(prefix, &keyring::address(record)?)?,
            pubkey: json.map_err(anyhow::Error::msg)?,
            mnemonic: String::new(),
            evm_addr: String::new(),
        })
    }

    fn print(self, format: &str, io: &mut Io) -> Result<()> {
        match format {
            "text" => writeln!(io.out, "{}", json_to_yaml(&go_json(&[self]))?)?,
            "json" => writeln!(io.out, "{}", go_json(&self))?,
            _ => {}
        }
        Ok(())
    }
}

pub fn run(args: KeysArgs, home: &Path, io: &mut Io) -> Result<()> {
    let config = config::load(home)?;
    let format = args.output.clone().unwrap_or(config.output);
    // Opened first for the error about its backend, as in Go.
    let mut keyring = args.keyring.open(home, &config.keyring_backend)?;
    match args.command {
        KeysCommand::Mnemonic { unsafe_entropy } => mnemonic(unsafe_entropy, io),
        KeysCommand::Add(add_args) => {
            if add_args.dry_run {
                keyring = Keyring::open("memory", home)?;
            }
            add(*add_args, &mut keyring, &format, io)
        }
        KeysCommand::Export { name, unarmored_hex, allow_unsafe } => {
            ensure!(
                unarmored_hex == allow_unsafe,
                "the flags unsafe and unarmored-hex must be used together"
            );
            if allow_unsafe {
                let sure = io.confirm(
                    "WARNING: The private key will be exported as an unarmored hexadecimal \
                     string. USE AT YOUR OWN RISK. Continue?",
                )?;
                if sure {
                    let key = keyring::private_key(&keyring.key(&name, io)?)?;
                    writeln!(io.out, "{}", hex::encode(key.bytes()))?;
                }
                return Ok(());
            }
            let passphrase = io.password("Enter passphrase to encrypt the exported key:")?;
            let armor = keyring.export(&name, &passphrase, io)?;
            Ok(writeln!(io.out, "{armor}")?)
        }
        KeysCommand::Import { name, keyfile } => {
            let armor = fs::read_to_string(&keyfile)
                .with_context(|| format!("open {}", keyfile.display()))?;
            let passphrase = io.password("Enter passphrase to decrypt your key:")?;
            keyring.import(&name, &armor, &passphrase, io)
        }
        KeysCommand::ImportHex { name, hex, key_type } => {
            ensure!(keyring.find(&name, io)?.is_none(), "cannot overwrite key: {name}");
            check_algorithm(&key_type)?;
            let bytes = hex::decode(hex.strip_prefix("0x").unwrap_or(&hex))?;
            keyring.save_private(&name, &PrivateKey::new(&bytes, false)?, io).map(drop)
        }
        KeysCommand::List { list_names } => list(list_names, &mut keyring, io),
        KeysCommand::ListKeyTypes => {
            Ok(writeln!(io.out, "Supported key types/algos:\n[\"secp256k1\"]")?)
        }
        KeysCommand::Show(show_args) => {
            show(show_args, args.output.is_some(), &mut keyring, &format, io)
        }
        KeysCommand::Delete { names, yes, force: _ } => {
            for name in names {
                let record = keyring.key(&name, io)?;
                if !yes && !io.confirm("Key reference will be deleted. Continue?")? {
                    continue;
                }
                keyring.delete(&name, io)?;
                let message = if is_reference(&record) {
                    "Public key reference deleted"
                } else {
                    "Key deleted forever (uh oh!)"
                };
                writeln!(io.err, "{message}")?;
            }
            Ok(())
        }
        KeysCommand::Rename { old_name, new_name, yes } => {
            keyring.key(&old_name, io)?;
            let prompt =
                format!("Key reference will be renamed from {old_name} to {new_name}. Continue?");
            if !yes && !io.confirm(&prompt)? {
                return Ok(());
            }
            keyring.rename(&old_name, &new_name, io)?;
            Ok(writeln!(
                io.err,
                "Key was successfully renamed from {old_name} to {new_name}"
            )?)
        }
        // Go reads only the flag here, not the configured format.
        KeysCommand::Parse { address } => {
            parse(&address, args.output.as_deref().unwrap_or("text"), io)
        }
        KeysCommand::Migrate => {
            keyring.list(io)?;
            Ok(writeln!(io.out, "Keys migration has been successfully executed.")?)
        }
    }
}

fn is_reference(record: &Record) -> bool {
    matches!(record.item, Some(record::Item::Ledger(_) | record::Item::Offline(_)))
}

/// The Go client registers only this one, although it reads other keys.
fn check_algorithm(name: &str) -> Result<()> {
    ensure!(name == "secp256k1", "provided algorithm {name:?} is not supported");
    Ok(())
}

fn mnemonic(own_entropy: bool, io: &mut Io) -> Result<()> {
    let entropy = if own_entropy {
        let typed = io.string(
            "> WARNING: Generate at least 256-bits of entropy and enter the results here:",
        )?;
        let length = typed.len();
        ensure!(
            length >= 43,
            "256-bits is 43 characters in Base-64, and 100 in Base-6. You entered {length}, \
             and probably want more"
        );
        if !io.confirm(&format!("> Input length: {length}"))? {
            return Ok(());
        }
        Sha256::digest(typed).into()
    } else {
        random::<32>()?
    };
    Ok(writeln!(io.out, "{}", hd::new_mnemonic(&entropy)?)?)
}

fn add(args: AddArgs, keyring: &mut Keyring, format: &str, io: &mut Io) -> Result<()> {
    ensure!(!args.ledger, "Ledger devices are not supported");
    check_algorithm(&args.key_type)?;
    ensure!(matches!(format, "text" | "json"), "invalid output format {format}");
    let name = &args.name;
    let replace = keyring.find(name, io)?.is_some();
    if replace {
        ensure!(io.confirm(&format!("override the existing name {name}"))?, "aborted");
    }
    let mut print = |record: &Record, mnemonic: &str, io: &mut Io| -> Result<()> {
        let mut output = KeyOutput::new(record, "nibi")?;
        if format == "json" {
            output.mnemonic = mnemonic.into();
            return output.print(format, io);
        }
        writeln!(io.err)?;
        output.print(format, io)?;
        if !mnemonic.is_empty() {
            writeln!(
                io.err,
                "\n**Important** write this mnemonic phrase in a safe place.\nIt is the only \
                 way to recover your account if you ever forget your password.\n\n{mnemonic}"
            )?;
        }
        Ok(())
    };

    let public = if !args.multisig.is_empty() && !args.dry_run {
        let mut keys = vec![];
        for part in &args.multisig {
            keys.push(keyring::public_key(&keyring.key(part, io)?)?.clone());
        }
        let threshold = check_threshold(args.multisig_threshold, keys.len())?;
        if !args.nosort {
            keys.sort_by_cached_key(|k| pubkey::address(k).unwrap_or_default());
        }
        Some((pubkey::multisig(threshold, keys), record::Item::Multi(record::Multi {})))
    } else if !args.pubkey.is_empty() {
        let key = any_from_json(&args.pubkey)?;
        pubkey::address(&key)?;
        Some((key, record::Item::Offline(record::Offline {})))
    } else {
        None
    };
    if let Some((key, item)) = public {
        let record = keyring::new_record(name, key, item);
        if replace {
            keyring.delete(name, io)?;
        }
        keyring.save(&record, io)?;
        return print(&record, "", io);
    }

    let mut mnemonic = String::new();
    if args.recover {
        mnemonic = io.string("Enter your bip39 mnemonic")?;
        ensure!(hd::is_mnemonic(&mnemonic), "invalid mnemonic");
    } else if args.interactive {
        mnemonic = io.string("Enter your bip39 mnemonic, or hit enter to generate one.")?;
        ensure!(mnemonic.is_empty() || hd::is_mnemonic(&mnemonic), "invalid mnemonic");
    }
    if mnemonic.is_empty() {
        mnemonic = hd::new_mnemonic(&random::<32>()?)?;
    }
    let mut passphrase = String::new();
    if args.interactive {
        passphrase = io.string(
            "Enter your bip39 passphrase. This is combined with the mnemonic to derive the seed. \
             Most users should just hit enter to use the default, \"\"",
        )?;
        ensure!(
            passphrase.is_empty() || io.string("Repeat the passphrase:")? == passphrase,
            "passphrases don't match"
        );
    }
    let path = match args.hd_path.as_str() {
        "" => format!("m/44'/{}'/{}'/0/{}", args.coin_type, args.account, args.index),
        path => path.into(),
    };
    let key = PrivateKey::new(&hd::derive(&mnemonic, &passphrase, &path)?, false)?;
    let same = keyring.find_address(&pubkey::address(&key.public())?, io)?;
    ensure!(
        same.is_none_or(|r| replace && r.name == *name),
        "duplicated address created"
    );
    // Only now, so that a failure above does not cost the user the old key.
    if replace {
        keyring.delete(name, io)?;
    }
    let record = keyring.save_private(name, &key, io)?;
    let show = !(args.recover || args.no_backup);
    print(&record, if show { &mnemonic } else { "" }, io)
}

fn check_threshold(threshold: i64, keys: usize) -> Result<u32> {
    ensure!(threshold > 0, "threshold must be a positive integer");
    ensure!(
        keys as i64 >= threshold,
        "threshold k of n multisignature: {keys} < {threshold}"
    );
    Ok(threshold as u32)
}

/// Prints JSON in both formats, as Nibiru's Go client does.
fn list(names_only: bool, keyring: &mut Keyring, io: &mut Io) -> Result<()> {
    let records = keyring.list(io)?;
    if records.is_empty() {
        return Ok(writeln!(io.out, "[]")?);
    }
    if names_only {
        for record in records {
            writeln!(io.out, "{}", record.name)?;
        }
        return Ok(());
    }
    let mut outputs = vec![];
    for record in &records {
        let mut output = KeyOutput::new(record, "nibi")?;
        if let Ok(address) = <[u8; 20]>::try_from(keyring::address(record)?) {
            output.evm_addr = evm::checksummed(&address);
        }
        outputs.push(output);
    }
    Ok(writeln!(io.out, "{}", go_json(&outputs))?)
}

/// Finds a key by its name or address.
fn fetch(keyring: &mut Keyring, name: &str, io: &mut Io) -> Result<Record> {
    let find = |keyring: &mut Keyring, io: &mut Io| {
        if let Some(record) = keyring.find(name, io)? {
            return Ok(record);
        }
        keyring.key_by_address(&pubkey::parse_address(name)?, io)
    };
    find(keyring, io).with_context(|| format!("{name} is not a valid name or address"))
}

fn show(
    args: ShowArgs,
    output_set: bool,
    keyring: &mut Keyring,
    format: &str,
    io: &mut Io,
) -> Result<()> {
    let record = if let [name] = &args.names[..] {
        fetch(keyring, name, io)?
    } else {
        let mut keys = vec![];
        for name in &args.names {
            keys.push(keyring::public_key(&fetch(keyring, name, io)?)?.clone());
        }
        let threshold = check_threshold(args.multisig_threshold, keys.len())?;
        let item = record::Item::Multi(record::Multi {});
        keyring::new_record("", pubkey::multisig(threshold, keys), item)
    };
    ensure!(
        !(args.address && args.pubkey),
        "cannot use both --address and --pubkey at once"
    );
    ensure!(
        !(output_set && (args.address || args.pubkey)),
        "cannot use --output with --address or --pubkey"
    );
    let prefix = match args.bech.as_str() {
        "acc" => "nibi",
        "val" => "nibivaloper",
        "cons" => "nibivalcons",
        other => bail!("invalid Bech32 prefix encoding provided: {other}"),
    };
    let output = KeyOutput::new(&record, prefix)?;
    if args.address {
        writeln!(io.out, "{}", output.address)?;
    } else if args.pubkey {
        writeln!(io.out, "{}", output.pubkey)?;
    } else {
        output.print(format, io)?;
    }
    Ok(())
}

fn parse(text: &str, format: &str, io: &mut Io) -> Result<()> {
    #[derive(Serialize)]
    struct Hex {
        human: String,
        bytes: String,
    }
    #[derive(Serialize)]
    struct Formats {
        formats: Vec<String>,
    }
    let text = text.trim();
    ensure!(!text.is_empty(), "couldn't parse empty input");
    let json = if let Ok(decoded) = CheckedHrpstring::new::<Bech32>(text) {
        go_json(&Hex {
            human: decoded.hrp().to_string(),
            bytes: hex::encode_upper(decoded.byte_iter().collect::<Vec<_>>()),
        })
    } else if let Ok(bytes) = hex::decode(text) {
        let prefixes = [
            "nibi",
            "nibipub",
            "nibivaloper",
            "nibivaloperpub",
            "nibivalcons",
            "nibivalconspub",
        ];
        let formats = prefixes.iter().map(|p| pubkey::bech32(p, &bytes)).collect::<Result<_>>()?;
        go_json(&Formats { formats })
    } else {
        bail!("couldn't find valid bech32 nor hex data");
    };
    match format {
        "text" => writeln!(io.out, "{}", json_to_yaml(&json)?)?,
        _ => writeln!(io.out, "{json}")?,
    }
    Ok(())
}
