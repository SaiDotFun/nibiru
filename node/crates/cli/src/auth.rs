//! `tx sign` and the other commands for transactions in files.

use std::fs;
use std::io::Read;
use std::path::{Path, PathBuf};

use anyhow::{anyhow, bail, ensure, Context as _, Result};
use base64::prelude::{Engine, BASE64_STANDARD};
use clap::{Args, Subcommand};
use nibiru_node_tx::{PubKey, SignerData};
use nibiru_std::proto::cosmos::crypto::multisig::v1beta1::{CompactBitArray, MultiSignature};
use nibiru_std::proto::cosmos::tx::signing::v1beta1::signature_descriptor::{data, Data};
use nibiru_std::proto::cosmos::tx::signing::v1beta1::{SignatureDescriptor, SignatureDescriptors};
use nibiru_std::proto::cosmos::tx::v1beta1::{mode_info, ModeInfo, SignerInfo, Tx};
use prost::Message;
use prost_types::Any;

use crate::context::to_json;
use crate::io::Io;
use crate::keyring;
use crate::proto_json::from_json;
use crate::pubkey::{self, MultisigKey};
use crate::tx::{needs_amino, sign_bytes, tx_json, TxContext, TxFlags, AMINO_JSON, DIRECT};

const SIGNATURES: &str = "cosmos.tx.signing.v1beta1.SignatureDescriptors";

#[derive(Subcommand)]
pub enum AuthTx {
    /// Sign a transaction generated offline
    Sign {
        file: PathBuf,
        #[command(flatten)]
        sign: SignFlags,
        /// Overwrite existing signatures with a new one. If disabled, new signature will be appended
        #[arg(long)]
        overwrite: bool,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Sign transaction batch files
    SignBatch {
        #[arg(required = true)]
        files: Vec<PathBuf>,
        #[command(flatten)]
        sign: SignFlags,
        /// Combine all message and generate single signed transaction for broadcast
        #[arg(long)]
        append: bool,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Generate multisig signatures for transactions generated offline
    #[command(alias = "multisign")]
    MultiSign {
        file: PathBuf,
        name: String,
        #[arg(required = true)]
        signatures: Vec<PathBuf>,
        /// Print only the generated signature, then exit
        #[arg(long)]
        signature_only: bool,
        #[command(flatten)]
        output: OutputDocument,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Assemble multisig transactions in batch from batch signatures
    #[command(alias = "multi-sign-batch")]
    MultisignBatch {
        file: PathBuf,
        name: String,
        #[arg(required = true)]
        signatures: Vec<PathBuf>,
        /// Disable sequence auto increment
        #[arg(long)]
        no_auto_increment: bool,
        #[command(flatten)]
        output: OutputDocument,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Validate transactions signatures
    ValidateSignatures {
        file: PathBuf,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Broadcast transactions generated offline
    Broadcast {
        file: PathBuf,
        #[command(flatten)]
        tx: Box<TxFlags>,
    },
    /// Encode transactions generated offline
    Encode { file: PathBuf },
    /// Decode a binary encoded transaction string
    Decode {
        tx: String,
        /// Treat input as hexadecimal instead of base64
        #[arg(long, short = 'x')]
        hex: bool,
    },
}

#[derive(Args)]
pub struct SignFlags {
    /// Address or key name of the multisig account on behalf of which the transaction shall be signed
    #[arg(long, default_value = "")]
    multisig: String,
    /// Print only the signatures
    #[arg(long)]
    signature_only: bool,
    #[command(flatten)]
    output: OutputDocument,
}

#[derive(Args)]
pub struct OutputDocument {
    /// The document will be written to the given file instead of STDOUT
    #[arg(long)]
    output_document: Option<PathBuf>,
}

impl OutputDocument {
    fn write(&self, text: &str, io: &mut Io) -> Result<()> {
        match self.output_document.as_ref().filter(|p| !p.as_os_str().is_empty()) {
            Some(path) => fs::write(path, text).with_context(|| path.display().to_string()),
            None => Ok(io.out.write_all(text.as_bytes())?),
        }
    }
}

pub fn run(command: AuthTx, home: &Path, io: &mut Io) -> Result<()> {
    match command {
        AuthTx::Sign { file, sign, overwrite, tx } => {
            let mut context = TxContext::new(*require_from(tx)?, home, io)?;
            let mut tx = read_tx(&file, io)?;
            sign_file(&mut context, &mut tx, &sign.multisig, overwrite, io)?;
            let only_signatures = sign.signature_only || !sign.multisig.is_empty();
            sign.output.write(&format!("{}\n", signed_json(&tx, only_signatures)?), io)
        }
        AuthTx::SignBatch { files, sign, append, tx } => {
            let mut context = TxContext::new(*require_from(tx)?, home, io)?;
            let txs = read_txs(&files, io)?;
            let txs = if append { vec![merge(&context, txs)?] } else { txs };
            let out = sign_batch(&mut context, txs, &sign, io)?;
            sign.output.write(&out, io)
        }
        AuthTx::MultiSign { file, name, signatures, signature_only, output, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            let mut tx = read_tx(&file, io)?;
            let key = multisig_key(&mut context, &name, io)?;
            use_state(&mut context, &pubkey::address(&key)?)?;
            let mut all = vec![];
            for path in &signatures {
                all.extend(read_signatures(&read(path, io)?)?);
            }
            combine(&context, &mut tx, &key, &all)?;
            output.write(&format!("{}\n", signed_json(&tx, signature_only)?), io)
        }
        AuthTx::MultisignBatch { file, name, signatures, no_auto_increment, output, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            let txs = read_txs(&[file], io)?;
            let key = multisig_key(&mut context, &name, io)?;
            let mut signers = vec![];
            for path in &signatures {
                let text = read(path, io)?;
                let lines = text.lines().map(read_signatures).collect::<Result<Vec<_>>>()?;
                signers.push(lines.concat());
            }
            use_state(&mut context, &pubkey::address(&key)?)?;
            let mut out = String::new();
            for (i, mut tx) in txs.into_iter().enumerate() {
                let of_tx: Vec<_> = signers
                    .iter()
                    .map(|s| s.get(i).cloned().context("a signature file has too few lines"))
                    .collect::<Result<_>>()?;
                combine(&context, &mut tx, &key, &of_tx)?;
                out += &format!("{}\n", tx_json(&tx)?);
                if !no_auto_increment {
                    context.sequence += 1;
                }
            }
            output.write(&out, io)
        }
        AuthTx::ValidateSignatures { file, tx } => {
            let mut context = TxContext::new(*tx, home, io)?;
            let tx = read_tx(&file, io)?;
            ensure!(validate(&mut context, &tx, io)?, "signatures validation failed");
            Ok(())
        }
        AuthTx::Broadcast { file, tx } => {
            ensure!(!tx.offline, "cannot broadcast tx during offline mode");
            let mut context = TxContext::new(*tx, home, io)?;
            let tx = read_tx(&file, io)?;
            context.broadcast(&tx, io)
        }
        AuthTx::Encode { file } => {
            let tx = read_tx(&file, io)?;
            Ok(writeln!(io.out, "{}", BASE64_STANDARD.encode(tx.encode_to_vec()))?)
        }
        AuthTx::Decode { tx, hex: is_hex } => {
            let bytes = if is_hex { hex::decode(tx)? } else { BASE64_STANDARD.decode(tx)? };
            nibiru_node_tx::decode(&bytes).map_err(|e| anyhow!("{e}"))?;
            // Without a newline, as in Go.
            Ok(write!(io.out, "{}", to_json("cosmos.tx.v1beta1.Tx", &bytes)?)?)
        }
    }
}

fn require_from(flags: Box<TxFlags>) -> Result<Box<TxFlags>> {
    let missing = [
        ("account-number", flags.offline && flags.account_number.is_none()),
        ("from", flags.from.is_empty()),
        ("sequence", flags.offline && flags.sequence.is_none()),
    ];
    let missing: Vec<_> =
        missing.iter().filter(|(_, m)| *m).map(|(name, _)| format!("{name:?}")).collect();
    ensure!(missing.is_empty(), "required flag(s) {} not set", missing.join(", "));
    Ok(flags)
}

/// `-` is standard input.
fn read(path: &Path, io: &mut Io) -> Result<String> {
    if path == Path::new("-") {
        let mut text = String::new();
        io.input.read_to_string(&mut text)?;
        return Ok(text);
    }
    fs::read_to_string(path).with_context(|| format!("open {}", path.display()))
}

fn parse_tx(json: &str) -> Result<Tx> {
    let bytes = from_json("cosmos.tx.v1beta1.Tx", json).context("tx parse error")?;
    Ok(Tx::decode(&*bytes)?)
}

fn read_tx(path: &Path, io: &mut Io) -> Result<Tx> {
    parse_tx(&read(path, io)?)
}

/// One transaction on each line.
fn read_txs(paths: &[PathBuf], io: &mut Io) -> Result<Vec<Tx>> {
    let mut txs = vec![];
    for path in paths {
        for line in read(path, io)?.lines() {
            txs.push(parse_tx(line)?);
        }
    }
    Ok(txs)
}

fn signers(tx: &Tx) -> Result<Vec<Vec<u8>>> {
    nibiru_node_tx::decode(&tx.encode_to_vec())
        .and_then(|tx| tx.signers())
        .map_err(|e| anyhow!("{e}"))
}

fn require_signer(tx: &Tx, address: &[u8], name: &str) -> Result<()> {
    let known = signers(tx)?.iter().any(|s| s == address);
    ensure!(known, "tx intended signer does not match the given signer: {name}");
    Ok(())
}

/// Takes the account's number and sequence from the chain, unless offline.
fn use_state(context: &mut TxContext, address: &[u8]) -> Result<()> {
    if !context.flags.offline {
        (context.account_number, context.sequence) = context.client()?.account(address)?;
    }
    Ok(())
}

fn multisig_key(context: &mut TxContext, name: &str, io: &mut Io) -> Result<Any> {
    let record =
        context.keyring.key(name, io).context("error getting keybase multisig account")?;
    let key = keyring::public_key(&record)?;
    ensure!(key.type_url == pubkey::MULTISIG, "{name} is not a multisig key");
    Ok(key.clone())
}

fn sign_file(
    context: &mut TxContext,
    tx: &mut Tx,
    multisig: &str,
    overwrite: bool,
    io: &mut Io,
) -> Result<()> {
    let name = context.from_name.clone();
    if multisig.is_empty() {
        let from = context.from.clone();
        require_signer(tx, &from, &name)?;
        use_state(context, &from)?;
        let record = context.keyring.key(&name, io)?;
        let default = if needs_amino(&record) { AMINO_JSON } else { DIRECT };
        let mode = context.sign_mode.unwrap_or(default);
        return context.sign(tx, &name, mode, overwrite, io);
    }
    let (_, multisig_name) = context.find_key(multisig, io)?;
    let key = multisig_key(context, &multisig_name, io)?;
    let record = context.keyring.key(&name, io)?;
    ensure!(
        MultisigKey::decode(&*key.value)?.public_keys.contains(keyring::public_key(&record)?),
        "signing key is not a part of multisig key"
    );
    sign_for(context, tx, &pubkey::address(&key)?, overwrite, io)
}

/// Signs with `--from` for the account at `address`.
fn sign_for(
    context: &mut TxContext,
    tx: &mut Tx,
    address: &[u8],
    overwrite: bool,
    io: &mut Io,
) -> Result<()> {
    let name = context.from_name.clone();
    require_signer(tx, address, &name)?;
    use_state(context, address)?;
    let mode = context.sign_mode.unwrap_or(AMINO_JSON);
    context.sign(tx, &name, mode, overwrite, io)
}

fn sign_batch(
    context: &mut TxContext,
    txs: Vec<Tx>,
    flags: &SignFlags,
    io: &mut Io,
) -> Result<String> {
    let mut out = String::new();
    let (name, from) = (context.from_name.clone(), context.from.clone());
    if flags.multisig.is_empty() {
        use_state(context, &from)?;
    }
    for mut tx in txs {
        if flags.multisig.is_empty() {
            require_signer(&tx, &from, &name)?;
            let record = context.keyring.key(&name, io)?;
            let default = if needs_amino(&record) { AMINO_JSON } else { DIRECT };
            let mode = context.sign_mode.unwrap_or(default);
            context.sign(&mut tx, &name, mode, true, io)?;
        } else {
            let (address, _) = context.find_key(&flags.multisig, io)?;
            sign_for(context, &mut tx, &address, true, io)?;
        }
        // Online, `sign_for` replaces this with the chain's sequence. Go does
        // the same, so a multisig batch of several needs --offline.
        context.sequence += 1;
        out += &format!("{}\n", signed_json(&tx, flags.signature_only)?);
    }
    Ok(out)
}

/// One transaction with the messages and gas of all, and the fee of the flags.
fn merge(context: &TxContext, txs: Vec<Tx>) -> Result<Tx> {
    let mut messages = vec![];
    let mut gas = 0u64;
    for tx in txs {
        let fee = tx.auth_info.and_then(|a| a.fee).unwrap_or_default();
        gas = gas.checked_add(fee.gas_limit).context("the gas limits overflow")?;
        messages.extend(tx.body.unwrap_or_default().messages);
    }
    context.merged(messages, gas)
}

/// The transaction, or only its signatures.
fn signed_json(tx: &Tx, only_signatures: bool) -> Result<String> {
    if !only_signatures {
        return tx_json(tx);
    }
    let infos = tx.auth_info.iter().flat_map(|a| &a.signer_infos);
    let signatures = infos
        .zip(&tx.signatures)
        .map(|(info, signature)| {
            Ok(SignatureDescriptor {
                public_key: info.public_key.clone(),
                data: info.mode_info.as_ref().map(|m| to_data(m, signature)).transpose()?,
                sequence: info.sequence,
            })
        })
        .collect::<Result<_>>()?;
    to_json(SIGNATURES, &SignatureDescriptors { signatures }.encode_to_vec())
}

fn read_signatures(json: &str) -> Result<Vec<SignatureDescriptor>> {
    Ok(SignatureDescriptors::decode(&*from_json(SIGNATURES, json)?)?.signatures)
}

/// From the form in a transaction to the one in a signature file.
fn to_data(mode: &ModeInfo, signature: &[u8]) -> Result<Data> {
    let sum = match mode.sum.as_ref().context("a signature has no mode")? {
        mode_info::Sum::Single(single) => data::Sum::Single(data::Single {
            mode: single.mode,
            signature: signature.to_vec().into(),
        }),
        mode_info::Sum::Multi(multi) => {
            let parts = MultiSignature::decode(signature)?.signatures;
            ensure!(parts.len() == multi.mode_infos.len(), "wrong number of multisig signatures");
            let signatures = multi
                .mode_infos
                .iter()
                .zip(&parts)
                .map(|(mode, part)| to_data(mode, part))
                .collect::<Result<_>>()?;
            data::Sum::Multi(data::Multi { bitarray: multi.bitarray.clone(), signatures })
        }
    };
    Ok(Data { sum: Some(sum) })
}

fn from_data(data: &Data) -> Result<(ModeInfo, Vec<u8>)> {
    Ok(match data.sum.as_ref().context("a signature has no data")? {
        data::Sum::Single(single) => {
            (crate::tx::single_mode(single.mode), single.signature.to_vec())
        }
        data::Sum::Multi(multi) => {
            let parts = multi.signatures.iter().map(from_data).collect::<Result<Vec<_>>>()?;
            let (mode_infos, signatures): (Vec<_>, Vec<_>) = parts.into_iter().unzip();
            let multi = mode_info::Multi { bitarray: multi.bitarray.clone(), mode_infos };
            let signatures = signatures.into_iter().map(Into::into).collect();
            (
                ModeInfo { sum: Some(mode_info::Sum::Multi(multi)) },
                MultiSignature { signatures }.encode_to_vec(),
            )
        }
    })
}

/// Which keys of a multisig have signed. The first key has the highest bit.
fn has_bit(bits: &CompactBitArray, i: usize) -> bool {
    bits.elems.get(i / 8).is_some_and(|byte| byte >> (7 - i % 8) & 1 == 1)
}

fn bit_count(bits: &CompactBitArray) -> usize {
    match bits.extra_bits_stored as usize {
        0 => bits.elems.len() * 8,
        extra => (bits.elems.len().saturating_sub(1)) * 8 + extra,
    }
}

/// Checks a signature, or all parts of a multisig one.
fn verify(tx: &Tx, key: &PubKey, data: &Data, signer: &SignerData) -> Result<()> {
    match (key, data.sum.as_ref().context("a signature has no data")?) {
        (PubKey::Multisig { threshold, keys }, data::Sum::Multi(multi)) => {
            let bits = multi.bitarray.clone().unwrap_or_default();
            let signed: Vec<_> =
                keys.iter().enumerate().filter(|(i, _)| has_bit(&bits, *i)).collect();
            ensure!(bit_count(&bits) == keys.len(), "bit array size is incorrect");
            ensure!(
                signed.len() >= *threshold as usize && signed.len() == multi.signatures.len(),
                "signature size is incorrect"
            );
            for ((_, key), data) in signed.into_iter().zip(&multi.signatures) {
                verify(tx, key, data, signer)?;
            }
            Ok(())
        }
        (PubKey::Multisig { .. }, _) => bail!("a multisig key needs a multisig signature"),
        (key, data::Sum::Single(single)) => {
            let bytes = sign_bytes(tx, single.mode, signer)?;
            ensure!(
                pubkey::verify(key, &bytes, &single.signature),
                "unable to verify single signer signature"
            );
            Ok(())
        }
        (_, data::Sum::Multi(_)) => bail!("a single key cannot have a multisig signature"),
    }
}

/// Makes a multisig signature from those of its members, after checking them.
fn combine(
    context: &TxContext,
    tx: &mut Tx,
    key: &Any,
    signatures: &[SignatureDescriptor],
) -> Result<()> {
    ensure!(
        !context.chain_id.is_empty(),
        "set the chain id with either the --chain-id flag or config file"
    );
    let members = MultisigKey::decode(&*key.value)?.public_keys;
    let mut parts: Vec<Option<Data>> = vec![None; members.len()];
    for signature in signatures {
        let member = signature.public_key.as_ref().context("a signature has no public key")?;
        let data = signature.data.as_ref().context("a signature has no data")?;
        let address = pubkey::bech32("nibi", &pubkey::address(member)?)?;
        let decoded = pubkey::decoded(member)?;
        let signer = SignerData {
            address: address.clone(),
            chain_id: context.chain_id.clone(),
            account_number: context.account_number,
            sequence: context.sequence,
            public_key: Some(decoded.clone()),
        };
        verify(tx, &decoded, data, &signer)
            .map_err(|_| anyhow!("couldn't verify signature for address {address}"))?;
        let i = members
            .iter()
            .position(|m| m == member)
            .with_context(|| format!("provided key of {address} doesn't exist in pubkeys"))?;
        parts[i] = Some(data.clone());
    }
    let mut elems = vec![0u8; members.len().div_ceil(8)];
    for (i, _) in parts.iter().enumerate().filter(|(_, p)| p.is_some()) {
        elems[i / 8] |= 1 << (7 - i % 8);
    }
    let bitarray = CompactBitArray {
        extra_bits_stored: (members.len() % 8) as u32,
        elems: elems.into(),
    };
    let signatures = parts.into_iter().flatten().collect();
    let multi = data::Multi { bitarray: Some(bitarray), signatures };
    let (mode, signature) = from_data(&Data { sum: Some(data::Sum::Multi(multi)) })?;
    let info = SignerInfo {
        public_key: Some(key.clone()),
        mode_info: Some(mode),
        sequence: context.sequence,
    };
    tx.auth_info.get_or_insert_with(Default::default).signer_infos = vec![info];
    tx.signatures = vec![signature.into()];
    Ok(())
}

fn validate(context: &mut TxContext, tx: &Tx, io: &mut Io) -> Result<bool> {
    let signers = signers(tx)?;
    writeln!(io.out, "Signers:")?;
    for (i, signer) in signers.iter().enumerate() {
        writeln!(io.out, "  {i}: {}", nibiru_node_fees::bech32_address(signer))?;
    }
    writeln!(io.out, "\nSignatures:")?;
    let infos = tx.auth_info.as_ref().map(|a| &a.signer_infos[..]).unwrap_or_default();
    ensure!(infos.len() == tx.signatures.len(), "wrong number of signatures");
    let mut success = infos.len() == signers.len();
    for (i, (info, signature)) in infos.iter().zip(&tx.signatures).enumerate() {
        let key = info.public_key.as_ref().context("a signature has no public key")?;
        let address = pubkey::address(key)?;
        let text = nibiru_node_fees::bech32_address(&address);
        let mut note = "OK";
        if signers.get(i) != Some(&address) {
            note = "ERROR: signature does not match its respective signer";
            success = false;
        }
        if !context.flags.offline && success {
            let Ok((account_number, sequence)) = context.client()?.account(&address) else {
                writeln!(io.err, "failed to get account: {text}")?;
                return Ok(false);
            };
            let key = pubkey::decoded(key)?;
            let signer = SignerData {
                address: text.clone(),
                chain_id: context.chain_id.clone(),
                account_number,
                sequence,
                public_key: Some(key.clone()),
            };
            let mode = info.mode_info.as_ref().context("a signature has no mode")?;
            if verify(tx, &key, &to_data(mode, signature)?, &signer).is_err() {
                return Ok(false);
            }
        }
        writeln!(io.out, "  {i}: {text}\t\t\t[{note}]")?;
    }
    writeln!(io.out)?;
    Ok(success)
}
