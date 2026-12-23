//! The messages that move value between bank coins and ERC-20 tokens:
//! `CreateFunToken`, `ConvertCoinToEvm` and `ConvertEvmToCoin` in
//! `evm/evmstate`.
//!
//! They are ordinary Cosmos messages. All their work, also inside the EVM,
//! counts on the transaction's own meter at store prices, so the order and
//! number of store operations is part of the behavior.

use crate::abi::{self, Type, Value};
use crate::address::{parse_bech32, parse_hex};
use crate::ethereum_tx::{json_logs, log_fields, proto_logs, typed};
use crate::exec::{BlockConfig, Evm, Message, MessageError, Receipt};
use crate::funtoken::{
    denom_key, evm_address, gained, mappings, succeeded, unpack, Mapping,
    CALL_GAS, QUERY_GAS,
};
use crate::journal::{Read, EVM_MODULE, EVM_READONLY};
use crate::layout::{self, EVM};
use crate::toll::Tolls;
use crate::{text, BlockProgress};
use nibiru_node_fees::{
    self as fees, bech32_address, check_recipient, module_address, sdk,
    validate_denom, Accounts, Coin, Error, Result, DENOM_UNIBI, WEI_PER_UNIBI,
};
use nibiru_node_store::{apply, store_key};
use nibiru_node_tx::Int;
use nibiru_node_types::{AnyMsg, Event, ExecResult, GasMeter, KvRead, KvWrite};
use nibiru_std::proto::cosmos::bank::v1beta1::{DenomUnit, Metadata};
use nibiru_std::proto::nibiru::sudo::Sudoers;
use prost::Message as _;
use revm::context_interface::JournalTr;
use revm::primitives::{hex, Address, Log, B256, U256};
use sha2::{Digest, Sha256};

pub const MSG_CREATE_FUNTOKEN: &str = "/eth.evm.v1.MsgCreateFunToken";
pub const MSG_CONVERT_COIN_TO_EVM: &str = "/eth.evm.v1.MsgConvertCoinToEvm";
pub const MSG_CONVERT_EVM_TO_COIN: &str = "/eth.evm.v1.MsgConvertEvmToCoin";

const DEPLOY_GAS: u64 = 2_500_000;
const MAINNET: u64 = 6900;
/// The token contract that the module deploys for a coin.
const ERC20_ARTIFACT: &str = include_str!(
    "../../../../evm/embeds/artifacts/contracts/ERC20MinterWithMetadataUpdates.sol/ERC20MinterWithMetadataUpdates.json"
);

/// The messages with text and addresses as bytes. The proto files call the
/// addresses strings, but Go sends 20 raw bytes and also accepts hex text.
mod wire {
    #[derive(Clone, PartialEq, prost::Message)]
    pub struct Create {
        #[prost(bytes = "vec", optional, tag = "1")]
        pub erc20: Option<Vec<u8>>,
        #[prost(bytes = "vec", tag = "2")]
        pub denom: Vec<u8>,
        #[prost(bytes = "vec", tag = "3")]
        pub sender: Vec<u8>,
        #[prost(bool, tag = "4")]
        pub allow_zero_decimals: bool,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct CoinToEvm {
        #[prost(bytes = "vec", optional, tag = "1")]
        pub to: Option<Vec<u8>>,
        #[prost(bytes = "vec", tag = "2")]
        pub sender: Vec<u8>,
        #[prost(message, optional, tag = "3")]
        pub coin: Option<Coin>,
        #[prost(bytes = "vec", tag = "4")]
        pub to_wasm: Vec<u8>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct EvmToCoin {
        #[prost(bytes = "vec", tag = "1")]
        pub sender: Vec<u8>,
        #[prost(bytes = "vec", optional, tag = "2")]
        pub erc20: Option<Vec<u8>>,
        #[prost(bytes = "vec", tag = "3")]
        pub amount: Vec<u8>,
        #[prost(bytes = "vec", tag = "4")]
        pub to: Vec<u8>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct Coin {
        #[prost(bytes = "vec", tag = "1")]
        pub denom: Vec<u8>,
        #[prost(bytes = "vec", tag = "2")]
        pub amount: Vec<u8>,
    }

    /// The module parameters that these messages use.
    #[derive(Clone, PartialEq, prost::Message)]
    pub struct Params {
        #[prost(bytes = "vec", tag = "9")]
        pub create_fee: Vec<u8>,
        #[prost(bytes = "vec", tag = "10")]
        pub wnibi: Vec<u8>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct CreateResponse {
        #[prost(message, optional, tag = "1")]
        pub mapping: Option<crate::funtoken::Mapping>,
    }
}

enum Parsed {
    Create {
        sender: String,
        erc20: Option<Address>,
        denom: String,
        allow_zero_decimals: bool,
    },
    CoinToEvm {
        sender: Vec<u8>,
        to: Address,
        to_wasm: Option<Vec<u8>>,
        coin: Coin,
    },
    EvmToCoin {
        sender: Vec<u8>,
        erc20: Address,
        amount: U256,
        to: Vec<u8>,
    },
}

/// Checks a message as Go does before the ante handler.
pub fn validate_funtoken_msg(msg: &AnyMsg) -> Result<()> {
    Parsed::new(msg).map(drop)
}

/// Runs one message for `sender`, who has already been authenticated. An error
/// leaves the state as it was. An unlimited `gas` must report a limit of
/// `u64::MAX`, because what is left limits the calls of tokens.
///
/// `progress` numbers the logs. Only its `last_error` can change.
pub fn run_funtoken_msg(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    block: &BlockConfig<'_>,
    progress: &mut BlockProgress,
    block_hash: B256,
    sender: &str,
    msg: &AnyMsg,
) -> Result<ExecResult> {
    let parsed = Parsed::new(msg)?;
    let signer = match &parsed {
        Parsed::Create { sender, .. } => fees::parse_bech32_address(sender)?,
        Parsed::CoinToEvm { sender, .. } | Parsed::EvmToCoin { sender, .. } => {
            sender.clone()
        }
    };
    if fees::parse_bech32_address(sender)? != signer {
        return Err(sdk::unauthorized(format!(
            "{sender} did not sign for the paying account"
        )));
    }
    let before = gas.used();
    let (data, events, writes) = {
        let mut tolls = Tolls::new(block.ctx.height);
        let mut evm = Evm::new(&*store, block, &Message::default())?;
        evm.state().meter = Some(&mut *gas);
        evm.hook = Some(&mut tolls);
        evm.last_error = progress.last_error.take();
        let mut run = Run {
            evm,
            block,
            progress,
            block_hash,
        };
        let result = run.run(parsed, &signer);
        run.progress.last_error = run.evm.last_error.take();
        let data = result?;
        let events = std::mem::take(&mut run.evm.state().events);
        (data, events, run.evm.into_store().into_batch())
    };
    apply(writes, store)?;
    Ok(ExecResult {
        data,
        events,
        gas_used: gas.used() - before,
    })
}

fn lossy(text: &[u8]) -> String {
    String::from_utf8_lossy(text).into_owned()
}

/// `EIP55Addr.Unmarshal`: 20 raw bytes or hex text.
fn wire_address(bytes: &[u8]) -> Result<Address> {
    if let Ok(raw) = Address::try_from(bytes) {
        return Ok(raw);
    }
    std::str::from_utf8(bytes)
        .ok()
        .and_then(|text| parse_hex(text.trim()))
        .ok_or_else(|| {
            sdk::tx_decode(format!(
                "invalid EVM address encoding: expected 20 raw bytes or a hex address, got {} bytes",
                bytes.len()
            ))
        })
}

fn wire_int(text: &[u8]) -> Result<Option<Int>> {
    if text.is_empty() {
        return Ok(None);
    }
    let int = Int::parse(text);
    int.map(Some)
        .ok_or_else(|| sdk::tx_decode("invalid integer"))
}

fn decode<M: prost::Message + Default>(msg: &AnyMsg) -> Result<M> {
    M::decode(msg.value.as_slice()).map_err(sdk::tx_decode)
}

/// `fmt.Errorf("prefix: %w", err)`, which loses the error's code. A panic and
/// a fault of the node pass through.
fn plain(prefix: &str, e: Error) -> Error {
    match e {
        Error::Abci { code, log, .. } if code != 111_222 => {
            sdk::internal(format!("{prefix}: {log}"))
        }
        e => e,
    }
}

impl Parsed {
    fn new(msg: &AnyMsg) -> Result<Self> {
        match msg.type_url.as_str() {
            MSG_CREATE_FUNTOKEN => Self::create(decode(msg)?),
            MSG_CONVERT_COIN_TO_EVM => Self::coin_to_evm(decode(msg)?),
            MSG_CONVERT_EVM_TO_COIN => Self::evm_to_coin(decode(msg)?),
            url => Err(sdk::unknown_request(format!(
                "unrecognized message route: {url}"
            ))),
        }
    }

    fn create(m: wire::Create) -> Result<Self> {
        let erc20 = m.erc20.as_deref().map(wire_address).transpose()?;
        let (sender, denom) = (lossy(&m.sender), text::from_bytes(&m.denom));
        parse_bech32(&sender)
            .map_err(|_| sdk::internal("invalid sender addr"))?;
        let either =
            "either the \"from_erc20\" or \"from_bank_denom\" must be set";
        match (erc20.is_some(), denom.is_empty()) {
            (false, true) => Err(sdk::internal(either)),
            (true, false) => {
                Err(sdk::internal(format!("{either} (but not both)")))
            }
            _ => Ok(Parsed::Create {
                sender,
                erc20,
                denom,
                allow_zero_decimals: m.allow_zero_decimals,
            }),
        }
    }

    fn coin_to_evm(m: wire::CoinToEvm) -> Result<Self> {
        let fail = |e: &str| {
            sdk::internal(format!("error in MsgConvertCoinToEvm: {e}"))
        };
        let to = m.to.as_deref().map(wire_address).transpose()?;
        let to = to.unwrap_or_default();
        let coin = m.coin.unwrap_or_default();
        let amount = wire_int(&coin.amount)?;
        let sender = parse_bech32(&lossy(&m.sender))
            .map_err(|e| fail(&format!("invalid sender addr: {e}")))?;
        let to_wasm = if m.to_wasm.is_empty() {
            None
        } else {
            let addr = parse_bech32(&lossy(&m.to_wasm))
                .ok()
                .filter(|a| a.len() == 32);
            Some(addr.ok_or_else(|| fail("invalid to_wasm_addr"))?)
        };
        match (&to_wasm, to.is_zero()) {
            (Some(_), false) => return Err(fail("multiple recipients")),
            (None, true) => return Err(fail("empty to_eth_addr")),
            _ => {}
        }
        let denom = lossy(&coin.denom);
        validate_denom(&denom).map_err(|e| fail(&e))?;
        let amount =
            amount.ok_or_else(|| sdk::panicked("nil pointer dereference"))?;
        if amount.negative {
            return Err(fail(&format!("negative coin amount: {amount}")));
        }
        Ok(Parsed::CoinToEvm {
            sender,
            to,
            to_wasm,
            coin: Coin::new(denom, amount.abs),
        })
    }

    fn evm_to_coin(m: wire::EvmToCoin) -> Result<Self> {
        let erc20 = m.erc20.as_deref().map(wire_address).transpose()?;
        let amount = wire_int(&m.amount)?;
        let sender = parse_bech32(&lossy(&m.sender)).map_err(|e| {
            sdk::internal(format!("invalid sender address: {e}"))
        })?;
        let to = lossy(&m.to);
        let to = match parse_hex(&to) {
            Some(to) => to.to_vec(),
            None => parse_bech32(&to).map_err(|e| {
                sdk::internal(format!(
                    "invalid bech32 or hex address: to_addr=\"{to}\": {e}"
                ))
            })?,
        };
        let erc20 = erc20
            .filter(|a| !a.is_zero())
            .ok_or_else(|| sdk::internal("empty erc20_addr"))?;
        let shown = amount.as_ref().map_or("<nil>".into(), Int::to_string);
        let amount = amount
            .filter(|a| !a.negative && !a.abs.is_zero())
            .ok_or_else(|| {
                sdk::internal(format!(
                    "amount must be positive: amount=\"{shown}\""
                ))
            })?;
        Ok(Parsed::EvmToCoin {
            sender,
            erc20,
            amount: amount.abs,
            to,
        })
    }
}

struct Run<'r, 'a> {
    evm: Evm<'a>,
    block: &'a BlockConfig<'a>,
    progress: &'r mut BlockProgress,
    block_hash: B256,
}

impl Run<'_, '_> {
    fn run(&mut self, msg: Parsed, signer: &[u8]) -> Result<Vec<u8>> {
        match msg {
            Parsed::Create {
                sender,
                erc20,
                denom,
                allow_zero_decimals,
            } => {
                self.create(&sender, signer, erc20, &denom, allow_zero_decimals)
            }
            Parsed::CoinToEvm {
                sender,
                to,
                to_wasm,
                coin,
            } => {
                self.tx_config()?;
                let to = match to_wasm {
                    Some(contract) => self.evm_address(&contract)?,
                    None => to,
                };
                let result = self.coin_to_evm(&sender, to, coin);
                self.commit(result)
            }
            Parsed::EvmToCoin {
                sender,
                erc20,
                amount,
                to,
            } => {
                self.tx_config()?;
                let from = self.evm_address(&sender)?;
                let to = if let Ok(to) = Address::try_from(to.as_slice()) {
                    let registry = self.evm.state().alias_registry.clone();
                    self.paid(|kv| {
                        layout::bank_address(kv, registry.as_deref(), to)
                    })?
                } else if to.len() == 32 {
                    to
                } else {
                    return Err(sdk::internal(format!(
                        "invalid address length: {}",
                        to.len()
                    )));
                };
                let result = if erc20 == self.wnibi()? {
                    self.unwrap_nibi(erc20, &sender, from, &to, amount)
                } else {
                    self.evm_to_coin(erc20, &sender, from, &to, amount)
                };
                self.commit(result)
            }
        }
    }

    /// Go commits a conversion in a deferred function, which also runs after a
    /// panic. The state is then dropped, but the gas of this work counts.
    fn commit(&mut self, result: Result<()>) -> Result<Vec<u8>> {
        let sdb = self.evm.state();
        match &result {
            Ok(()) => sdb.commit()?,
            Err(
                Error::Node(nibiru_node_types::Error::OutOfGas { .. })
                | Error::Abci { code: 111_222, .. },
            ) => {
                let _ = sdb.remove_destroyed();
            }
            Err(_) => {}
        }
        result.map(|()| vec![])
    }

    fn paid<T>(&mut self, f: impl FnOnce(&mut dyn KvWrite) -> T) -> T {
        self.evm.state().paid(f)
    }

    /// `TxConfig` reads the block's transaction and log count. Go has a record
    /// of 8 bytes for each one that is not zero. Here `BlockProgress` holds them.
    fn tx_config(&mut self) -> Result<()> {
        let counts = [self.progress.tx_index, self.progress.log_count];
        for (item, count) in [2, 3].into_iter().zip(counts) {
            let key = item_key("transient_evm", item);
            let record = (count != 0).then(|| vec![0; 8]);
            self.evm
                .state()
                .charge_as_if(&key, record, |kv, key| kv.get(key).map(drop))?;
        }
        Ok(())
    }

    fn params(&mut self) -> Result<wire::Params> {
        let raw = self.paid(|kv| kv.get(&item_key(EVM, 3)))?;
        wire::Params::decode(raw.unwrap_or_default().as_slice())
            .map_err(|_| layout::corrupt("evm params").into())
    }

    fn wnibi(&mut self) -> Result<Address> {
        let wnibi = self.params()?.wnibi;
        Ok(Address::try_from(wnibi.as_slice()).unwrap_or_default())
    }

    /// Starts the calls of this message: Go reads the sender's nonce and then
    /// the module's configuration.
    fn new_evm(&mut self, origin: Address) -> Result<()> {
        self.evm.state().charge(&[Read::Nonce(origin)])?;
        self.config(origin)
    }

    /// `GetEVMConfig`, which looks up the proposer for the coinbase address.
    fn config(&mut self, origin: Address) -> Result<()> {
        self.params()?;
        let proposer = &self.block.ctx.proposer;
        let by_key = |prefix: u8, addr: &[u8]| {
            let len = addr.len() as u8;
            store_key("staking", &[&[prefix, len], addr].concat())
        };
        let operator = self.paid(|kv| kv.get(&by_key(0x22, proposer)))?;
        if let Some(operator) = operator {
            self.paid(|kv| kv.get(&by_key(0x21, &operator)))?;
        }
        self.evm.ctx.tx.caller = origin;
        Ok(())
    }

    fn evm_address(&mut self, addr: &[u8]) -> Result<Address> {
        let registry = self.evm.state().alias_registry.clone();
        self.paid(|kv| evm_address(kv, registry.as_deref(), addr))?
            .map_err(sdk::internal)
    }

    fn by_denom(&mut self, denom: &str) -> Result<Vec<Mapping>> {
        let key = denom_key(denom).map_err(sdk::panicked)?;
        Ok(self.paid(|kv| mappings(kv, 7, &key))?)
    }

    fn by_erc20(&mut self, erc20: Address) -> Result<Vec<Mapping>> {
        Ok(self.paid(|kv| mappings(kv, 6, &erc20[..]))?)
    }

    fn emit(&mut self, events: Vec<Event>) {
        self.evm.state().events.extend(events);
    }

    fn module_account(&mut self) -> Result<()> {
        self.paid(|kv| {
            Accounts::ensure_module(kv, "evm", &["minter", "burner"])
        })?;
        Ok(())
    }

    fn pay_module(&mut self, from: &[u8], coins: &[Coin]) -> Result<()> {
        self.module_account()?;
        self.send(from, &EVM_MODULE[..], coins)
    }

    fn pay_from_module(&mut self, to: &[u8], coins: &[Coin]) -> Result<()> {
        check_recipient(to, &bech32_address(to))?;
        self.send(&EVM_MODULE[..], to, coins)
    }

    fn send(&mut self, from: &[u8], to: &[u8], coins: &[Coin]) -> Result<()> {
        let bank = self.block.bank;
        let events = self.paid(|kv| bank.send(kv, from, to, coins))?;
        self.emit(events);
        Ok(())
    }

    fn burn(&mut self, coins: &[Coin]) -> Result<()> {
        self.module_account()?;
        let bank = self.block.bank;
        let events = self.paid(|kv| bank.burn(kv, &EVM_MODULE[..], coins))?;
        self.emit(events);
        Ok(())
    }

    fn mint(&mut self, coins: &[Coin]) -> Result<()> {
        self.module_account()?;
        let bank = self.block.bank;
        let events = self.paid(|kv| bank.mint(kv, &EVM_MODULE[..], coins))?;
        self.emit(events);
        Ok(())
    }

    /// `CallContract`. Go commits after its own calls, but not after the
    /// calls that ask or move tokens on behalf of someone.
    fn call(&mut self, msg: Message, commit: bool) -> Result<Receipt> {
        let limit = msg.gas_limit;
        let receipt =
            self.evm.call_contract(msg, commit).map_err(|e| match e {
                MessageError::Node(e) => e.into(),
                e => sdk::internal(e),
            })?;
        succeeded(&receipt, limit).map_err(sdk::internal)?;
        Ok(receipt)
    }

    /// All but a 64th of the remaining gas, and at most `cap`.
    fn gas_limit(&mut self, cap: u64) -> u64 {
        let meter = &self.evm.state().meter;
        let left = meter
            .as_ref()
            .map_or(0, |m| m.limit().saturating_sub(m.used()));
        (left - left / 64).min(cap)
    }

    fn read_token(&mut self, erc20: Address, data: Vec<u8>) -> Result<Vec<u8>> {
        let msg = Message {
            from: EVM_READONLY,
            to: Some(erc20),
            gas_limit: self.gas_limit(QUERY_GAS),
            data: data.into(),
            ..Default::default()
        };
        Ok(self.call(msg, false)?.output.to_vec())
    }

    fn balance_of(&mut self, erc20: Address, who: Address) -> Result<U256> {
        let data = abi::call("balanceOf(address)", &[abi::addr(who)]);
        let output = self.read_token(erc20, data)?;
        let balance = unpack(Type::Uint, &output).map_err(sdk::internal)?;
        Ok(balance.uint())
    }

    /// Transfers, and returns what the recipient gained and the logs so far.
    fn transfer(
        &mut self,
        erc20: Address,
        from: Address,
        to: Address,
        amount: U256,
    ) -> Result<(U256, Vec<Log>)> {
        let prefix = "failed to retrieve recipient balance";
        let before =
            self.balance_of(erc20, to).map_err(|e| e.context(prefix))?;
        let data =
            abi::call("transfer(address,uint256)", &[abi::addr(to), amount]);
        let msg = Message {
            from,
            to: Some(erc20),
            gas_limit: self.gas_limit(CALL_GAS),
            data: data.into(),
            ..Default::default()
        };
        let output = self.call(msg, false)?.output;
        let logs = self.logs();
        let moved = unpack(Type::Bool, &output).map_err(sdk::internal)?;
        if !matches!(moved, Value::Bool(true)) {
            return Err(sdk::internal(
                "transfer executed but returned success=false",
            ));
        }
        let after = self.balance_of(erc20, to).map_err(|e| e.context(prefix))?;
        let gain = gained(before, after, to, erc20).map_err(sdk::internal)?;
        Ok((gain, logs))
    }

    /// Calls a token as its owner, the module, or as the holder of WNIBI.
    fn execute(
        &mut self,
        from: Address,
        erc20: Address,
        value: U256,
        data: Vec<u8>,
    ) -> Result<Vec<Log>> {
        let msg = Message {
            from,
            to: Some(erc20),
            value,
            gas_limit: CALL_GAS,
            data: data.into(),
            ..Default::default()
        };
        self.call(msg, true)?;
        Ok(self.logs())
    }

    fn logs(&mut self) -> Vec<Log> {
        self.evm.state().logs().to_vec()
    }

    fn create(
        &mut self,
        sender: &str,
        signer: &[u8],
        erc20: Option<Address>,
        denom: &str,
        allow_zero_decimals: bool,
    ) -> Result<Vec<u8>> {
        if self.block.evm_chain_id == MAINNET {
            self.check_creator(sender, signer)?;
        }
        let fee = self.params()?.create_fee;
        let fee = wire_int(&fee)?
            .ok_or_else(|| sdk::panicked("nil pointer dereference"))?;
        let fee = coins(&Coin::new(DENOM_UNIBI, fee.abs));
        self.pay_module(signer, &fee).map_err(|e| {
            plain("unable to pay the \"create_fun_token_fee\"", e)
        })?;
        self.burn(&fee).map_err(|e| {
            plain(
                "failed to burn the \"create_fun_token_fee\" after payment",
                e,
            )
        })?;

        let from_coin = erc20.is_none();
        let (erc20, denom) = match erc20 {
            Some(erc20) => {
                (erc20, self.coin_for_token(erc20, allow_zero_decimals)?)
            }
            None => (
                self.token_for_coin(denom, allow_zero_decimals)?,
                denom.to_string(),
            ),
        };
        let mapping = Mapping {
            erc20: erc20.to_vec(),
            denom,
            from_coin,
        };
        self.insert(erc20, &mapping)?;
        self.emit(vec![typed(
            "EventFunTokenCreated",
            vec![
                ("bank_denom", text::json_string(&mapping.denom)),
                ("creator", text::json_string(sender)),
                (
                    "erc20_contract_address",
                    text::json_string(&erc20.to_string()),
                ),
                ("is_made_from_coin", mapping.from_coin.to_string()),
            ],
        )]);
        let mapping = Some(mapping);
        Ok(wire::CreateResponse { mapping }.encode_to_vec())
    }

    /// On mainnet only the chain's operators create mappings.
    fn check_creator(&mut self, sender: &str, signer: &[u8]) -> Result<()> {
        let raw = self.paid(|kv| kv.get(&item_key("sudo", 1)))?;
        let allowed = raw
            .map(|raw| Sudoers::decode(raw.as_slice()))
            .transpose()
            .map_err(|_| layout::corrupt("sudoers"))?
            .is_some_and(|sudoers| {
                let actor = bech32_address(signer);
                actor == sudoers.root
                    || sudoers.roles.iter().any(|r| {
                        r.role == "chain_params" && r.members.contains(&actor)
                    })
            });
        let authority = bech32_address(&module_address("gov"));
        if allowed || sender == authority {
            return Ok(());
        }
        Err(sdk::internal(format!(
            "invalid signing authority, expected governance account {authority} or x/sudo root/chain_params member. Sender was {sender}"
        )))
    }

    /// Deploys a token for a coin and returns its address.
    fn token_for_coin(
        &mut self,
        denom: &str,
        allow_zero_decimals: bool,
    ) -> Result<Address> {
        self.check_denom_is_free(denom)?;
        let metadata = self.metadata(denom)?.ok_or_else(|| {
            sdk::internal(format!(
                "bank coin denom should have bank metadata for denom \"{denom}\""
            ))
        })?;
        let prefix = "failed to deploy ERC20 for bank coin";
        self.evm.state().charge(&[Read::Nonce(EVM_MODULE)])?;
        let erc20 = EVM_MODULE.create(self.evm.state().nonce(EVM_MODULE)?);
        let decimals = token_decimals(&metadata, allow_zero_decimals)
            .map_err(|e| {
                sdk::internal(format!(
                    "{prefix}: metadata unsuitable to create FunToken mapping for Bank Coin \"{}\": {e}. Fix this with \"MsgSudoSetDenomMetadata\" or \"MsgSetDenomMetadata\"",
                    metadata.base
                ))
            })?;
        let mut data = token_bytecode()?;
        data.extend(abi::encode(
            &[None, None, Some(U256::from(decimals))],
            &[
                abi::bytes_tail(metadata.name.as_bytes()),
                abi::bytes_tail(metadata.symbol.as_bytes()),
            ],
        ));
        self.new_evm(EVM_MODULE)?;
        self.tx_config()?;
        let msg = Message {
            from: EVM_MODULE,
            gas_limit: DEPLOY_GAS,
            data: data.into(),
            ..Default::default()
        };
        self.call(msg, true).map_err(|e| {
            e.context("failed to deploy ERC20 contract").context(prefix)
        })?;
        let logs = proto_logs(
            &self.logs(),
            self.block.ctx.height,
            self.progress,
            B256::ZERO,
            self.block_hash,
        );
        self.emit(vec![typed("EventTxLog", vec![("logs", json_logs(&logs))])]);
        self.check_token_is_free(erc20)?;
        Ok(erc20)
    }

    /// Describes a token as a coin and returns its denom.
    fn coin_for_token(
        &mut self,
        erc20: Address,
        allow_zero_decimals: bool,
    ) -> Result<String> {
        self.check_token_is_free(erc20)?;
        self.tx_config()?;
        self.new_evm(EVM_MODULE)?;
        // Go asks the token on a branch of the state that it throws away.
        let start = self.evm.state().checkpoint();
        let name = self.token_text(erc20, "name")?;
        let symbol = self.token_text(erc20, "symbol")?;
        let decimals = self.token_decimals(erc20)?;
        // Go drops the state of these calls but keeps their events.
        let sdb = self.evm.state();
        let events = std::mem::take(&mut sdb.events);
        sdb.checkpoint_revert(start);
        sdb.events = events;

        let denom = format!("erc20/{erc20}");
        if self.metadata(&denom)?.is_some() {
            return Err(sdk::internal(format!(
                "bank coin denom already registered with denom \"{denom}\""
            )));
        }
        self.check_denom_is_free(&denom)?;
        let unit = |denom: &str, exponent| DenomUnit {
            denom: denom.into(),
            exponent,
            aliases: vec![],
        };
        let mut metadata = Metadata {
            description: format!("ERC20 token \"{erc20}\" represented as a Bank Coin with a corresponding FunToken mapping"),
            denom_units: vec![unit(&denom, 0)],
            base: denom.clone(),
            display: denom.clone(),
            name: name.clone(),
            symbol: symbol.clone(),
            ..Default::default()
        };
        if decimals > 0 {
            metadata.display = format!("decimals_denom_for-{denom}");
            let display = unit(&metadata.display, decimals.into());
            metadata.denom_units.push(display);
        }
        token_decimals(&metadata, allow_zero_decimals).map_err(|e| {
            sdk::internal(format!("metadata unsuitable to create FunToken mapping for ERC20 \"{erc20}\": {e}"))
        })?;
        // The token chose these two texts, and they need not be UTF-8.
        metadata.name.clear();
        metadata.symbol.clear();
        let mut record = metadata.encode_to_vec();
        for (tag, value) in [(5, name), (6, symbol)] {
            let value = text::to_bytes(&value);
            prost::encoding::bytes::encode(tag, &value, &mut record);
        }
        self.paid(|kv| kv.set(&metadata_key(&denom), &record))?;
        Ok(denom)
    }

    fn token_text(&mut self, erc20: Address, method: &str) -> Result<String> {
        let output =
            self.read_token(erc20, abi::call(&format!("{method}()"), &[]))?;
        let value = unpack(Type::String, &output).map_err(|_| {
            sdk::internal(format!("failed to decode response for method {method}; unable to unpack as string or bytes32"))
        })?;
        Ok(value.string())
    }

    fn token_decimals(&mut self, erc20: Address) -> Result<u8> {
        let output = self.read_token(erc20, abi::call("decimals()", &[]))?;
        unpack(Type::Uint, &output)
            .ok()
            .and_then(|value| u8::try_from(value.uint()).ok())
            .ok_or_else(|| {
                sdk::internal("failed to decode response for method decimals; unable to unpack as uint8 or uint256")
            })
    }

    fn metadata(&mut self, denom: &str) -> Result<Option<Metadata>> {
        let raw = self.paid(|kv| kv.get(&metadata_key(denom)))?;
        Ok(raw
            .map(|raw| Metadata::decode(raw.as_slice()))
            .transpose()
            .map_err(|_| layout::corrupt("denom metadata"))?)
    }

    fn check_denom_is_free(&mut self, denom: &str) -> Result<()> {
        if self.by_denom(denom)?.is_empty() {
            return Ok(());
        }
        Err(sdk::internal(format!(
            "funtoken mapping already created for bank denom \"{denom}\""
        )))
    }

    fn check_token_is_free(&mut self, erc20: Address) -> Result<()> {
        if self.by_erc20(erc20)?.is_empty() {
            return Ok(());
        }
        Err(sdk::internal(format!(
            "funtoken mapping already created for ERC20 \"{erc20}\""
        )))
    }

    fn insert(&mut self, erc20: Address, mapping: &Mapping) -> Result<()> {
        let denom = &mapping.denom;
        validate_denom(denom)
            .map_err(|e| sdk::internal(format!("FunTokenError: {e}")))?;
        let id = Sha256::digest(format!("{erc20}|{denom}"));
        let by_denom = denom_key(denom).map_err(sdk::panicked)?;
        let key = |index: u8, owner: &[u8]| {
            store_key(EVM, &[&[index], owner, &id[..]].concat())
        };
        self.paid(|kv| {
            // Go looks for an older mapping. The callers have excluded one.
            kv.get(&key(5, &[]))?;
            kv.set(&key(5, &[]), &mapping.encode_to_vec())?;
            kv.set(&key(6, &erc20[..]), &[])?;
            kv.set(&key(7, &by_denom), &[])
        })?;
        Ok(())
    }

    fn coin_to_evm(
        &mut self,
        sender: &[u8],
        to: Address,
        coin: Coin,
    ) -> Result<()> {
        if coin.denom == DENOM_UNIBI {
            return self.wrap_nibi(sender, to, coin);
        }
        let denom = &coin.denom;
        let mut found = self.by_denom(denom)?;
        let (Some(mapping), true) = (found.pop(), found.is_empty()) else {
            return Err(sdk::internal(if found.is_empty() {
                format!("funtoken for bank denom \"{denom}\" does not exist")
            } else {
                format!("multiple funtokens for bank denom \"{denom}\" found")
            }));
        };
        let (erc20, paid) = (mapping.erc20()?, coins(&coin));
        let logs = if mapping.from_coin {
            self.pay_module(sender, &paid).map_err(|e| {
                e.context("failed to send coins to module account")
            })?;
            self.new_evm(EVM_MODULE)?;
            let args = [abi::addr(to), coin.amount];
            let data = abi::call("mint(address,uint256)", &args);
            self.execute(EVM_MODULE, erc20, U256::ZERO, data)?
        } else {
            self.pay_module(sender, &paid)
                .map_err(|e| e.context("error sending Bank Coins to the EVM"))?;
            self.burn(&paid)
                .map_err(|e| e.context("failed to burn coins"))?;
            self.new_evm(EVM_MODULE)?;
            self.transfer(erc20, EVM_MODULE, to, coin.amount)
                .map_err(|e| e.context("failed to transfer ERC-20 tokens"))?
                .1
        };
        self.coin_to_evm_event(sender, erc20, to, &coin, &logs);
        Ok(())
    }

    fn coin_to_evm_event(
        &mut self,
        sender: &[u8],
        erc20: Address,
        to: Address,
        coin: &Coin,
        logs: &[Log],
    ) {
        self.emit(vec![typed(
            "EventConvertCoinToEvm",
            vec![
                ("bank_coin", json_coin(coin)),
                (
                    "erc20_contract_address",
                    text::json_string(&erc20.to_string()),
                ),
                ("evm_logs", json_short_logs(logs)),
                ("sender", text::json_string(&bech32_address(sender))),
                ("to_eth_addr", text::json_string(&to.to_string())),
            ],
        )]);
    }

    fn check_wnibi(&mut self, name: &str, wnibi: Address) -> Result<()> {
        let sdb = self.evm.state();
        sdb.charge(&[Read::CodeSize(wnibi)])?;
        if sdb.code_size(wnibi)? > 0 {
            return Ok(());
        }
        Err(sdk::internal(format!(
            "{name}: canonical WNIBI address in state is a not a smart contract: canonical WNIBI {wnibi}"
        )))
    }

    /// Wraps the sender's NIBI and passes the WNIBI on.
    fn wrap_nibi(
        &mut self,
        sender: &[u8],
        to: Address,
        coin: Coin,
    ) -> Result<()> {
        let bank = self.block.bank;
        let has = self.paid(|kv| bank.balance(kv, sender, DENOM_UNIBI))?;
        if has < coin.amount {
            return Err(sdk::internal(format!(
                "ConvertCoinToEvm: insufficient funds to convert NIBI into WNIBI, balance {has}{DENOM_UNIBI}, msg.BankCoin {coin}"
            )));
        }
        let wnibi = self.wnibi()?;
        self.check_wnibi("ConvertCoinToEvm", wnibi)?;
        let from = self.evm_address(sender)?;
        let wei = coin
            .amount
            .checked_mul(WEI_PER_UNIBI)
            .ok_or_else(|| layout::corrupt("NIBI balance"))?;
        self.new_evm(from)?;

        let query = "ConvertCoinToEvm: failed to query ERC20 balance";
        let before =
            self.balance_of(wnibi, from).map_err(|e| plain(query, e))?;
        let mut logs = self
            .execute(from, wnibi, wei, abi::call("deposit()", &[]))
            .map_err(|e| {
                plain("failed to convert NIBI to WNIBI via WNIBI.deposit", e)
            })?;
        let after = self.balance_of(wnibi, from).map_err(|e| plain(query, e))?;
        if after.checked_sub(before) != Some(wei) {
            return Err(sdk::internal(format!(
                "WNIBI deposit failed: deposit amount {wei}, balBefore {before}, balAfter {after}"
            )));
        }
        let (gain, sent) = self
            .transfer(wnibi, from, to, wei)
            .map_err(|e| plain("failed to convert WNIBI to NIBI", e))?;
        if gain != wei {
            return Err(sdk::internal(format!(
                "ConvertCoinToEvm: transfer of WNIBI succeeded but did not deliver the correct number of tokens: transfer amount {wei}, balance increase {gain}, senderHex {from}, recipient {to}"
            )));
        }
        // Go reports the logs of the deposit twice.
        logs.extend(sent);
        self.coin_to_evm_event(sender, wnibi, to, &coin, &logs);
        Ok(())
    }

    fn evm_to_coin(
        &mut self,
        erc20: Address,
        sender: &[u8],
        from: Address,
        to: &[u8],
        amount: U256,
    ) -> Result<()> {
        let mut found = self.by_erc20(erc20)?;
        let (Some(mapping), true) = (found.pop(), found.is_empty()) else {
            return Err(sdk::internal(format!(
                "no FunToken mapping exists for ERC20 \"{erc20}\""
            )));
        };
        let (coin, logs) = if mapping.from_coin {
            self.new_evm(EVM_MODULE)?;
            let args = [abi::addr(from), amount];
            let data = abi::call("burnFromAuthority(address,uint256)", &args);
            let logs = self.execute(EVM_MODULE, erc20, U256::ZERO, data)?;
            let coin = Coin::new(mapping.denom, amount);
            self.pay_from_module(to, &coins(&coin)).map_err(|e| {
                e.context("failed to send coins from module to account")
            })?;
            (coin, logs)
        } else {
            self.new_evm(from)?;
            let (gain, logs) = self
                .transfer(erc20, from, EVM_MODULE, amount)
                .map_err(|e| e.context("failed to transfer ERC20 tokens"))?;
            let coin = Coin::new(mapping.denom, gain);
            self.mint(&coins(&coin))
                .map_err(|e| e.context("failed to mint coins"))?;
            self.pay_from_module(to, &coins(&coin))
                .map_err(|e| e.context("failed to send coins to recipient"))?;
            (coin, logs)
        };
        self.evm_to_coin_event(erc20, sender, from, to, &coin, &logs);
        Ok(())
    }

    fn evm_to_coin_event(
        &mut self,
        erc20: Address,
        sender: &[u8],
        from: Address,
        to: &[u8],
        coin: &Coin,
        logs: &[Log],
    ) {
        self.emit(vec![typed(
            "EventConvertEvmToCoin",
            vec![
                ("bank_coin", json_coin(coin)),
                (
                    "erc20_contract_address",
                    text::json_string(&erc20.to_string()),
                ),
                ("evm_logs", json_short_logs(logs)),
                ("sender", text::json_string(&bech32_address(sender))),
                ("sender_eth_addr", text::json_string(&from.to_string())),
                ("to_address", text::json_string(&bech32_address(to))),
            ],
        )]);
    }

    /// Unwraps the sender's WNIBI and passes the NIBI on.
    fn unwrap_nibi(
        &mut self,
        wnibi: Address,
        sender: &[u8],
        from: Address,
        to: &[u8],
        wei: U256,
    ) -> Result<()> {
        self.new_evm(from)?;
        self.check_wnibi("ConvertEvmToCoin", wnibi)?;
        let query = "ConvertEvmToCoin: failed to query ERC20 balance";
        let before =
            self.balance_of(wnibi, from).map_err(|e| plain(query, e))?;
        if before < wei {
            return Err(sdk::internal(format!(
                "ConvertEvmToCoin: insufficient funds to convert WNIBI into NIBI: WNIBI balance {before}, withdrawamount {wei}"
            )));
        }
        let data = abi::call("withdraw(uint256)", &[wei]);
        let logs = self.execute(from, wnibi, U256::ZERO, data).map_err(|e| {
            plain("failed to convert WNIBI to NIBI via WNIBI.withdraw", e)
        })?;
        let after = self.balance_of(wnibi, from).map_err(|e| plain(query, e))?;
        if before.checked_sub(after) != Some(wei) {
            return Err(sdk::internal(format!(
                "WNIBI withdraw failed: {{ withdraw amount: {wei}, balBefore: {before}, balAfter: {after} }}"
            )));
        }
        let sdb = self.evm.state();
        sdb.charge(&[Read::Balance(from)])?;
        let has = sdb.balance(from)?;
        if has < wei {
            return Err(sdk::internal(format!(
                "sender has insufficient funds in NIBI {{ balance: {has}, transfer amount: {wei} }}"
            )));
        }
        if sender != to {
            let bank = self.block.bank;
            let events = self.paid(|kv| bank.sub_wei(kv, sender, wei))?;
            self.emit(events);
            let events = self.paid(|kv| bank.add_wei(kv, to, wei))?;
            self.emit(events);
        }
        let coin = Coin::new(DENOM_UNIBI, wei / WEI_PER_UNIBI);
        self.evm_to_coin_event(wnibi, sender, from, to, &coin, &logs);
        Ok(())
    }
}

/// The key of a record that a store holds once.
fn item_key(store: &str, prefix: u8) -> Vec<u8> {
    store_key(store, &[&[prefix][..], &[0; 8]].concat())
}

fn metadata_key(denom: &str) -> Vec<u8> {
    store_key("bank", &[&[1], text::to_bytes(denom).as_slice()].concat())
}

/// `sdk.NewCoins`, which drops a coin of nothing.
fn coins(coin: &Coin) -> Vec<Coin> {
    if coin.amount.is_zero() {
        vec![]
    } else {
        vec![coin.clone()]
    }
}

fn json_coin(coin: &Coin) -> String {
    format!(
        "{{\"denom\":{},\"amount\":\"{}\"}}",
        text::json_string(&coin.denom),
        coin.amount
    )
}

/// Logs as `LogLite`.
fn json_short_logs(logs: &[Log]) -> String {
    let logs: Vec<String> = logs
        .iter()
        .map(|log| {
            let topics: Vec<String> =
                log.data.topics().iter().map(hex::encode_prefixed).collect();
            let address = log.address.to_string();
            format!("{{{}}}", log_fields(&address, &topics, &log.data.data))
        })
        .collect();
    format!("[{}]", logs.join(","))
}

fn token_bytecode() -> Result<Vec<u8>> {
    #[derive(serde::Deserialize)]
    struct Artifact {
        bytecode: String,
    }
    let artifact: Artifact = serde_json::from_str(ERC20_ARTIFACT)
        .map_err(|_| layout::corrupt("ERC-20 artifact"))?;
    Ok(hex::decode(artifact.bytecode)
        .map_err(|_| layout::corrupt("ERC-20 bytecode"))?)
}

/// `ValidateFunTokenBankMetadata`: the decimals of a token for this coin.
fn token_decimals(
    metadata: &Metadata,
    allow_zero_decimals: bool,
) -> std::result::Result<u8, String> {
    check_metadata(metadata)
        .map_err(|e| format!("invalid token metadata: {e}"))?;
    // Go keeps the low byte of the exponent.
    let decimals = metadata.denom_units.last().map_or(0, |u| u.exponent as u8);
    if decimals == 0 && !allow_zero_decimals {
        return Err("got ERC20.decimals = 0, which is considered an error unless \"allow_zero_decimals\" is true".into());
    }
    Ok(decimals)
}

/// `Metadata.Validate` of the bank module.
fn check_metadata(m: &Metadata) -> std::result::Result<(), String> {
    for (field, value) in [("name", &m.name), ("symbol", &m.symbol)] {
        if value.trim().is_empty() {
            return Err(format!("{field} field cannot be blank"));
        }
    }
    for (field, denom) in [("base", &m.base), ("display", &m.display)] {
        validate_denom(denom)
            .map_err(|e| format!("invalid metadata {field} denom: {e}"))?;
    }
    let units = &m.denom_units;
    for (i, unit) in units.iter().enumerate() {
        let denom = &unit.denom;
        if i == 0 {
            if *denom != m.base {
                return Err(format!("metadata's first denomination unit must be the one with base denom '{}'", m.base));
            }
            if unit.exponent != 0 {
                return Err(format!(
                    "the exponent for base denomination unit {} must be 0",
                    m.base
                ));
            }
        } else if units[i - 1].exponent >= unit.exponent {
            return Err("denom units should be sorted asc by exponent".into());
        }
        if units[..i].iter().any(|u| u.denom == *denom) {
            return Err(format!("duplicate denomination unit {denom}"));
        }
        validate_denom(denom).map_err(|e| format!("invalid denom unit: {e}"))?;
        for (j, alias) in unit.aliases.iter().enumerate() {
            if unit.aliases[..j].contains(alias) {
                return Err(format!(
                    "duplicate denomination unit alias {alias}"
                ));
            }
            if alias.trim().is_empty() {
                return Err(format!(
                    "alias for denom unit {denom} cannot be blank"
                ));
            }
        }
    }
    if !units.iter().any(|u| u.denom == m.display) {
        return Err(format!(
            "metadata must contain a denomination unit with display denom '{}'",
            m.display
        ));
    }
    Ok(())
}
