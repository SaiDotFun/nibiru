//! Builds, signs and sends transactions.

use std::path::Path;
use std::time::Duration;

use anyhow::{anyhow, bail, ensure, Context as _, Result};
use clap::{Args, Subcommand};
use nibiru_node_fees::Coin;
use nibiru_node_tx::{SignMode, SignerData};
use nibiru_std::proto::cosmos::base::v1beta1::Coin as ProtoCoin;
use nibiru_std::proto::cosmos::crypto::keyring::v1::{record, Record};
use nibiru_std::proto::cosmos::crypto::multisig::v1beta1::MultiSignature;
use nibiru_std::proto::cosmos::tx::v1beta1::{
    mode_info, AuthInfo, Fee, ModeInfo, SignDocDirectAux, SignerInfo, SimulateRequest, Tip, Tx,
    TxBody,
};
use prost::Message;
use prost_types::Any;

use crate::coin::{parse_coins, parse_dec_coins, DecCoin};
use crate::context::{check_format, print_json, print_proto, to_json, Client, TX_RESPONSE};
use crate::io::Io;
use crate::keyring::{self, hd, Keyring};
use crate::keys::KeyringFlags;
use crate::pubkey::{self, MultisigKey};
use crate::{auth, bank, config, evm, wasm};

pub const DIRECT: i32 = 1;
const DIRECT_AUX: i32 = 3;
pub const AMINO_JSON: i32 = 127;

const DEFAULT_GAS_PRICE: &str = "0.025unibi";
const DEFAULT_GAS: u64 = 200_000;

#[derive(Subcommand)]
pub enum TxCommand {
    /// Bank transaction subcommands
    #[command(subcommand)]
    Bank(bank::BankTx),
    /// Wasm transaction subcommands
    #[command(subcommand)]
    Wasm(wasm::WasmTx),
    /// x/evm transaction subcommands
    #[command(subcommand)]
    Evm(evm::EvmTx),
    #[command(flatten)]
    Auth(auth::AuthTx),
}

#[derive(Args)]
pub struct TxFlags {
    #[command(flatten)]
    pub keyring: KeyringFlags,
    /// Output format (text|json)
    #[arg(long, short)]
    pub output: Option<String>,
    /// Name or address of private key with which to sign
    #[arg(long, default_value = "")]
    pub from: String,
    /// The account number of the signing account (offline mode only)
    #[arg(long, short)]
    pub account_number: Option<u64>,
    /// The sequence number of the signing account (offline mode only)
    #[arg(long, short)]
    pub sequence: Option<u64>,
    /// Note to add a description to the transaction (previously --memo)
    #[arg(long, default_value = "")]
    pub note: String,
    /// Fees to pay along with transaction; eg: 10unibi
    #[arg(long)]
    pub fees: Option<String>,
    /// Gas prices in decimal format to determine the transaction fee (default 0.025unibi when fees are omitted; set an empty or zero price to opt out)
    #[arg(long)]
    pub gas_prices: Option<String>,
    /// <host>:<port> to tendermint rpc interface for this chain
    #[arg(long)]
    pub node: Option<String>,
    /// Factor to be multiplied against the estimate returned by the tx simulation
    #[arg(long, default_value_t = 1.05)]
    pub gas_adjustment: f64,
    /// Transaction broadcasting mode (sync|async)
    #[arg(long, short)]
    pub broadcast_mode: Option<String>,
    /// Perform a simulation of a transaction, but don't broadcast it
    #[arg(long)]
    pub dry_run: bool,
    /// Build an unsigned transaction and write it to STDOUT
    #[arg(long)]
    pub generate_only: bool,
    /// Offline mode (does not allow any online functionality)
    #[arg(long)]
    pub offline: bool,
    /// Skip tx broadcasting prompt confirmation
    #[arg(long, short)]
    pub yes: bool,
    /// Choose sign mode (direct|amino-json|direct-aux), this is an advanced feature
    #[arg(long, default_value = "")]
    pub sign_mode: String,
    /// Set a block timeout height to prevent the tx from being committed past a certain height
    #[arg(long, default_value_t = 0)]
    pub timeout_height: u64,
    /// Fee payer pays fees for the transaction instead of deducting from the signer
    #[arg(long, default_value = "")]
    pub fee_payer: String,
    /// Fee granter grants fees for the transaction
    #[arg(long, default_value = "")]
    pub fee_granter: String,
    /// Tip for the fee payer. Only valid with --aux
    #[arg(long, default_value = "")]
    pub tip: String,
    /// Generate aux signer data instead of sending a tx
    #[arg(long)]
    pub aux: bool,
    /// The network chain ID
    #[arg(long)]
    pub chain_id: Option<String>,
    /// Gas limit per transaction; set to "auto" to estimate automatically (default 200000)
    #[arg(long, default_value = "")]
    pub gas: String,
    /// Not supported by this client
    #[arg(long, hide = true)]
    pub ledger: bool,
}

/// The flags of a command that sends a transaction, checked and combined with
/// the configuration.
pub struct TxContext {
    pub flags: TxFlags,
    pub keyring: Keyring,
    pub chain_id: String,
    /// Empty without `--from`.
    pub from: Vec<u8>,
    /// Empty when an address stands in for a key.
    pub from_name: String,
    pub account_number: u64,
    pub sequence: u64,
    /// Unset lets the command choose.
    pub sign_mode: Option<i32>,
    format: String,
    node: String,
    broadcast_mode: String,
    gas: u64,
    simulate: bool,
    fees: Vec<Coin>,
    gas_prices: Vec<DecCoin>,
    client: Option<Client>,
}

impl TxContext {
    pub fn new(flags: TxFlags, home: &Path, io: &mut Io) -> Result<Self> {
        ensure!(!flags.ledger, "Ledger devices are not supported");
        let config = config::load(home)?;
        let backend = if flags.dry_run { "memory" } else { &config.keyring_backend };
        let keyring = if flags.dry_run {
            Keyring::open("memory", home)?
        } else {
            flags.keyring.open(home, backend)?
        };
        let format = match &flags.output {
            Some(format) => format.clone(),
            None if flags.aux => "json".into(),
            None => config.output,
        };
        check_format(&format)?;
        for address in [&flags.fee_payer, &flags.fee_granter] {
            if !address.is_empty() {
                pubkey::parse_address(address)?;
            }
        }
        let sign_mode = match flags.sign_mode.as_str() {
            "" if flags.aux => Some(DIRECT_AUX),
            "" => None,
            "direct" => Some(DIRECT),
            "amino-json" => Some(AMINO_JSON),
            "direct-aux" => Some(DIRECT_AUX),
            mode => bail!("unknown sign mode {mode}, use direct, amino-json or direct-aux"),
        };
        let (gas, simulate) = match flags.gas.as_str() {
            "" => (DEFAULT_GAS, false),
            "auto" => (0, true),
            gas => (gas.parse().map_err(|_| anyhow!("gas must be either integer or auto"))?, false),
        };
        let (account_number, sequence) = match (flags.offline, flags.account_number, flags.sequence)
        {
            (true, Some(number), Some(sequence)) => (number, sequence),
            (true, ..) => bail!("account-number and sequence must be set in offline mode"),
            // Go ignores the flags in this mode.
            (false, ..) => (0, 0),
        };
        let default_price = if flags.fees.is_none() { DEFAULT_GAS_PRICE } else { "" };
        let gas_prices = parse_dec_coins(flags.gas_prices.as_deref().unwrap_or(default_price))?;
        let mut context = Self {
            fees: parse_coins(flags.fees.as_deref().unwrap_or_default())?,
            gas_prices,
            keyring,
            chain_id: flags.chain_id.clone().unwrap_or(config.chain_id),
            node: flags.node.clone().unwrap_or(config.node),
            broadcast_mode: flags.broadcast_mode.clone().unwrap_or(config.broadcast_mode),
            from: vec![],
            from_name: String::new(),
            account_number,
            sequence,
            sign_mode,
            format,
            gas,
            simulate,
            client: None,
            flags,
        };
        let from = context.flags.from.clone();
        (context.from, context.from_name) = context.find_key(&from, io)?;
        Ok(context)
    }

    /// The address and name behind a key name or address. An unsigned
    /// transaction needs no key, only its address.
    pub fn find_key(&mut self, from: &str, io: &mut Io) -> Result<(Vec<u8>, String)> {
        if from.is_empty() {
            return Ok((vec![], String::new()));
        }
        let address = pubkey::parse_address(from);
        if self.flags.dry_run {
            let address = address
                .context("a valid bech32 address must be provided in simulation mode")?;
            return Ok((address, String::new()));
        }
        let record = match address {
            Ok(address) if self.flags.generate_only => return Ok((address, String::new())),
            Ok(address) => self.keyring.key_by_address(&address, io)?,
            Err(_) => self.keyring.key(from, io)?,
        };
        Ok((keyring::address(&record)?, record.name))
    }

    /// The sender as text, empty without `--from`.
    pub fn sender(&self) -> String {
        nibiru_node_fees::bech32_address(&self.from)
    }

    /// Connects on first use.
    pub fn client(&mut self) -> Result<&Client> {
        if self.client.is_none() {
            self.client = Some(Client::connect(&self.node)?);
        }
        Ok(self.client.as_ref().expect("just set"))
    }

    /// Prints, simulates or sends a transaction with these messages, as the
    /// flags say.
    pub fn run(&mut self, messages: Vec<Any>, io: &mut Io) -> Result<()> {
        if self.flags.aux {
            return self.print_aux(messages, io);
        }
        let (offline, only_print) = (self.flags.offline, self.flags.generate_only);
        let estimate = self.simulate || self.flags.dry_run;
        if !offline && (estimate || !only_print) {
            let (number, sequence) = {
                let from = self.from.clone();
                self.client()?.account(&from)?
            };
            (self.account_number, self.sequence) = (number, sequence);
        }
        if estimate {
            ensure!(!offline, "cannot estimate gas in offline mode");
            self.estimate_gas(&messages, io)?;
        }
        if only_print {
            let tx = self.unsigned(messages, self.gas)?;
            return Ok(writeln!(io.out, "{}", tx_json(&tx)?)?);
        }
        if self.flags.dry_run {
            return Ok(());
        }
        let mut tx = self.unsigned(messages, self.gas)?;
        if !self.flags.yes {
            print_json(&tx_json(&tx)?, &self.format, io)?;
            io.out.flush()?;
            let answer = io.confirm("confirm transaction before signing and broadcasting");
            if !matches!(answer, Ok(true)) {
                writeln!(io.err, "cancelled transaction")?;
                return answer.map(drop);
            }
        }
        let name = self.from_name.clone();
        let mode = self.sign_mode.unwrap_or(DIRECT);
        self.sign(&mut tx, &name, mode, true, io)?;
        self.broadcast(&tx, io)
    }

    pub fn broadcast(&mut self, tx: &Tx, io: &mut Io) -> Result<()> {
        let mode = self.broadcast_mode.clone();
        let response = self.client()?.broadcast(tx.encode_to_vec(), &mode)?;
        print_proto(TX_RESPONSE, &response, &self.format, io)
    }

    fn unsigned(&self, messages: Vec<Any>, gas: u64) -> Result<Tx> {
        let flags = &self.flags;
        if flags.offline && flags.generate_only {
            ensure!(
                self.chain_id.is_empty(),
                "chain ID cannot be used when offline and generate-only flags are set"
            );
        } else {
            ensure!(!self.chain_id.is_empty(), "chain ID required but not specified");
        }
        let mut fees = self.fees.clone();
        if !self.gas_prices.is_empty() {
            ensure!(
                fees.iter().all(|c| c.amount.is_zero()),
                "cannot provide both fees and gas prices"
            );
            fees = self.gas_prices.iter().map(|p| p.times(gas)).collect::<Result<_>>()?;
        }
        ensure!(
            !hd::is_mnemonic(&flags.note.to_lowercase()),
            "cannot provide a valid mnemonic seed in the memo field"
        );
        Ok(Tx {
            body: Some(TxBody {
                messages,
                memo: flags.note.clone(),
                timeout_height: flags.timeout_height,
                ..Default::default()
            }),
            auth_info: Some(AuthInfo {
                fee: Some(Fee {
                    amount: fees.iter().map(proto_coin).collect(),
                    gas_limit: gas,
                    payer: flags.fee_payer.clone(),
                    granter: flags.fee_granter.clone(),
                }),
                ..Default::default()
            }),
            signatures: vec![],
        })
    }

    /// Go takes the fee of a merged batch from `--fees` alone.
    pub fn merged(&self, messages: Vec<Any>, gas: u64) -> Result<Tx> {
        let flags = &self.flags;
        let fee = Fee {
            amount: self.fees.iter().map(proto_coin).collect(),
            gas_limit: gas,
            payer: flags.fee_payer.clone(),
            granter: flags.fee_granter.clone(),
        };
        let body = TxBody { messages, memo: flags.note.clone(), ..Default::default() };
        let auth_info = AuthInfo { fee: Some(fee), ..Default::default() };
        Ok(Tx { body: Some(body), auth_info: Some(auth_info), signatures: vec![] })
    }

    /// Signs with the key called `name`. Without `overwrite`, the signature
    /// goes after those that the transaction has.
    pub fn sign(
        &mut self,
        tx: &mut Tx,
        name: &str,
        mode: i32,
        overwrite: bool,
        io: &mut Io,
    ) -> Result<()> {
        let record = self.keyring.key(name, io)?;
        let key = keyring::public_key(&record)?;
        let info = SignerInfo {
            public_key: Some(key.clone()),
            mode_info: Some(single_mode(mode)),
            sequence: self.sequence,
        };
        let auth = tx.auth_info.get_or_insert_with(Default::default);
        if overwrite {
            auth.signer_infos.clear();
            tx.signatures.clear();
        }
        ensure!(
            auth.signer_infos.len() == tx.signatures.len(),
            "the transaction has {} signers and {} signatures",
            auth.signer_infos.len(),
            tx.signatures.len()
        );
        auth.signer_infos.push(info);
        tx.signatures.push(Default::default());
        let direct: usize =
            auth.signer_infos.iter().filter_map(|i| i.mode_info.as_ref()).map(count_direct).sum();
        ensure!(
            direct <= 1,
            "txs signed with CLI can have maximum 1 DIRECT signer: feature not supported"
        );
        let signer = SignerData {
            address: pubkey::bech32("nibi", &keyring::address(&record)?)?,
            chain_id: self.chain_id.clone(),
            account_number: self.account_number,
            sequence: self.sequence,
            public_key: Some(pubkey::decoded(key)?),
        };
        let bytes = sign_bytes(tx, mode, &signer)?;
        let signature = self.keyring.sign(name, &bytes, io)?;
        *tx.signatures.last_mut().expect("just added") = signature.into();
        Ok(())
    }

    fn print_aux(&mut self, messages: Vec<Any>, io: &mut Io) -> Result<()> {
        ensure!(
            self.sign_mode == Some(DIRECT_AUX),
            "--aux works only with the sign mode direct-aux in this client"
        );
        let from = self.from.clone();
        if !self.flags.offline {
            (self.account_number, self.sequence) = self.client()?.account(&from)?;
        }
        let tip = parse_coins(&self.flags.tip)?;
        ensure!(!from.is_empty(), "tipper must be a bech32 address: invalid address");
        let record = self.keyring.key(&self.from_name, io)?;
        let body = TxBody { messages, ..Default::default() };
        let doc = SignDocDirectAux {
            body_bytes: body.encode_to_vec().into(),
            public_key: record.pub_key.clone(),
            chain_id: self.chain_id.clone(),
            account_number: self.account_number,
            sequence: self.sequence,
            tip: Some(Tip {
                amount: tip.iter().map(proto_coin).collect(),
                tipper: self.sender(),
            }),
        };
        let name = self.from_name.clone();
        let signature = self.keyring.sign(&name, &doc.encode_to_vec(), io)?;
        let data = nibiru_std::proto::cosmos::tx::v1beta1::AuxSignerData {
            address: self.sender(),
            sign_doc: Some(doc),
            mode: DIRECT_AUX,
            sig: signature.into(),
        };
        let data = data.encode_to_vec();
        print_proto("cosmos.tx.v1beta1.AuxSignerData", &data, &self.format, io)
    }

    /// Simulates until the gas limit covers what the simulation with that limit
    /// used. The limit is part of the transaction and changes its cost.
    fn estimate_gas(&mut self, messages: &[Any], io: &mut Io) -> Result<()> {
        let adjustment = self.flags.gas_adjustment;
        adjusted_gas(0, adjustment)?;
        let signer = if self.simulate && !self.flags.dry_run && !self.from_name.is_empty() {
            let name = self.from_name.clone();
            Some(self.keyring.key(&name, io)?)
        } else {
            None
        };
        let mut limit = 0;
        for call in 0..4 {
            let tx = self.simulation(messages, limit, signer.as_ref())?;
            let used = simulate(self.client()?, tx)
                .with_context(|| format!("gas simulation with limit {limit} failed"))?;
            let allowance = if used == 0 { 0 } else { self.allowance() };
            let total = used.checked_add(allowance).context("gas estimate overflows uint64")?;
            let required = adjusted_gas(total, adjustment)?;
            if call >= 2 && required <= limit {
                self.gas = limit;
                writeln!(
                    io.err,
                    "gas estimate: {limit} (measured: {used}, estimation allowance: {allowance}, \
                     adjustment: {adjustment})"
                )?;
                return Ok(());
            }
            limit = limit.max(required);
        }
        bail!(
            "automatic gas estimate did not stabilize after 4 simulations; retry with an explicit \
             --gas limit or a larger --gas-adjustment"
        )
    }

    fn simulation(&self, messages: &[Any], gas: u64, signer: Option<&Record>) -> Result<Vec<u8>> {
        let mut tx = self.unsigned(messages.to_vec(), gas)?;
        let mode = single_mode(self.sign_mode.unwrap_or(DIRECT));
        let key = match signer {
            Some(record) => keyring::public_key(record)?.clone(),
            None => pubkey::single(pubkey::SECP256K1, vec![]),
        };
        let (mode, signature) = if key.type_url == pubkey::MULTISIG {
            let threshold = MultisigKey::decode(&*key.value)?.threshold as usize;
            let signatures = vec![Default::default(); threshold];
            let modes = mode_info::Multi { bitarray: None, mode_infos: vec![mode; threshold] };
            let mode = ModeInfo { sum: Some(mode_info::Sum::Multi(modes)) };
            (mode, MultiSignature { signatures }.encode_to_vec())
        } else {
            (mode, vec![])
        };
        let info =
            SignerInfo { public_key: Some(key), mode_info: Some(mode), sequence: self.sequence };
        tx.auth_info.get_or_insert_with(Default::default).signer_infos.push(info);
        tx.signatures.push(signature.into());
        Ok(tx.encode_to_vec())
    }

    /// Gas of writes that a real run does and a simulation does not: the
    /// block's transaction counter, and the first fee of each denomination.
    fn allowance(&self) -> u64 {
        const READ: (u64, u64) = (1000, 3);
        const WRITE: (u64, u64) = (2000, 30);
        const COUNTER_BYTES: u64 = 1 + 8 + 4;
        let counter = READ.0 + READ.1 * COUNTER_BYTES + WRITE.0 + WRITE.1 * COUNTER_BYTES;
        let denoms: Vec<&str> = if self.fees.is_empty() {
            self.gas_prices.iter().map(|p| p.denom.as_str()).collect()
        } else {
            self.fees.iter().filter(|c| !c.amount.is_zero()).map(|c| c.denom.as_str()).collect()
        };
        // The key is a prefix byte, the denomination, a zero byte and the
        // address with its length. The value is one byte.
        let key = |denom: &str| 1 + denom.len() as u64 + 1 + 1 + 20;
        counter + denoms.iter().map(|d| WRITE.0 + WRITE.1 * (key(d) + 1)).sum::<u64>()
    }
}

/// `total * adjustment`, rounded up, without the errors of binary fractions.
fn adjusted_gas(total: u64, adjustment: f64) -> Result<u64> {
    ensure!(
        adjustment.is_finite() && adjustment >= 1.0,
        "gas adjustment must be finite and at least 1; got {adjustment}"
    );
    let text = adjustment.to_string();
    let (whole, fraction) = text.split_once('.').unwrap_or((&text, ""));
    let adjusted = || {
        let factor: u128 = format!("{whole}{fraction}").parse().ok()?;
        let scale = 10u128.checked_pow(fraction.len() as u32)?;
        let product = factor.checked_mul(u128::from(total))?;
        u64::try_from(product.div_ceil(scale)).ok()
    };
    adjusted().context("adjusted gas estimate overflows uint64")
}

fn simulate(client: &Client, tx: Vec<u8>) -> Result<u64> {
    use nibiru_std::proto::cosmos::base::abci::v1beta1::GasInfo;
    #[derive(Clone, PartialEq, Message)]
    struct Response {
        #[prost(message, optional, tag = "1")]
        gas_info: Option<GasInfo>,
    }
    let request = SimulateRequest { tx_bytes: tx.into(), ..Default::default() }.encode_to_vec();
    let path = "/cosmos.tx.v1beta1.Service/Simulate";
    let mut delay = Duration::from_millis(25);
    loop {
        match client.try_query(path, request.clone(), 0)? {
            Err(e) if e.commit_pending && delay <= Duration::from_millis(800) => {
                std::thread::sleep(delay);
                delay *= 2;
            }
            Err(e) => bail!(e.message),
            Ok(response) => {
                let info = Response::decode(response)?.gas_info;
                return Ok(info.context("gas simulation returned no gas information")?.gas_used);
            }
        }
    }
}

pub fn single_mode(mode: i32) -> ModeInfo {
    ModeInfo { sum: Some(mode_info::Sum::Single(mode_info::Single { mode })) }
}

fn count_direct(info: &ModeInfo) -> usize {
    match &info.sum {
        Some(mode_info::Sum::Single(single)) => usize::from(single.mode == DIRECT),
        Some(mode_info::Sum::Multi(multi)) => multi.mode_infos.iter().map(count_direct).sum(),
        None => 0,
    }
}

/// What a signer signs over in this mode.
pub fn sign_bytes(tx: &Tx, mode: i32, signer: &SignerData) -> Result<Vec<u8>> {
    let mode = match mode {
        DIRECT => SignMode::Direct,
        DIRECT_AUX => SignMode::DirectAux,
        AMINO_JSON => SignMode::LegacyAminoJson,
        other => SignMode::Other(other),
    };
    let tx = nibiru_node_tx::decode(&tx.encode_to_vec()).map_err(|e| anyhow!("{e}"))?;
    tx.sign_bytes(mode, signer).map_err(|e| anyhow!("{e}"))
}

pub fn tx_json(tx: &Tx) -> Result<String> {
    to_json("cosmos.tx.v1beta1.Tx", &tx.encode_to_vec())
}

fn proto_coin(coin: &Coin) -> ProtoCoin {
    ProtoCoin { denom: coin.denom.clone(), amount: coin.amount.to_string() }
}

/// Whether amino JSON is the only mode that this key can sign with.
pub fn needs_amino(record: &Record) -> bool {
    matches!(record.item, Some(record::Item::Ledger(_) | record::Item::Multi(_)))
}

pub fn run(command: TxCommand, home: &Path, io: &mut Io) -> Result<()> {
    match command {
        TxCommand::Bank(command) => bank::run_tx(command, home, io),
        TxCommand::Wasm(command) => wasm::run_tx(command, home, io),
        TxCommand::Evm(command) => evm::run_tx(command, home, io),
        TxCommand::Auth(command) => auth::run(command, home, io),
    }
}

#[cfg(test)]
mod tests {
    use super::adjusted_gas;

    #[test]
    fn adjusted_gas_is_exact() {
        // In floating point, 100 * 1.1 is a little above 110.
        assert_eq!(adjusted_gas(100, 1.1).unwrap(), 110);
        assert_eq!(adjusted_gas(101, 1.05).unwrap(), 107);
        assert_eq!(adjusted_gas(u64::MAX, 1.0).unwrap(), u64::MAX);
        assert!(adjusted_gas(u64::MAX, 1.05).is_err());
        assert!(adjusted_gas(1, 0.9).is_err());
        assert!(adjusted_gas(1, f64::NAN).is_err());
    }
}
