//! Checks for Cosmos transactions, in the order of `app.NewAnteHandlerNonEVM`.

use base64::prelude::{Engine, BASE64_STANDARD};
use nibiru_node_fees::{
    bech32_address, check_min_gas_prices, cosmos_priority, deduct_fee,
    parse_bech32_address, sdk, Account, Accounts, Bank, Coin, Error, GasKv,
    Result, TxGas, U256,
};
use nibiru_node_store::store_key;
use nibiru_node_tx::{
    message_signers, BitArray, DecodedTx, ModeInfo, PubKey, SignMode,
    SignatureData, SignerData,
};
use nibiru_node_types::{AnyMsg, Event, KvRead, KvWrite};
use nibiru_std::proto::cosmos::auth::v1beta1::Params;
use prost::Message;

use crate::keys::{address, amino_bytes, verify_single};
use crate::sudo::{sudo_contract, zero_gas_actors};
use crate::{
    reject_quarantined, validate_contract_json, Admitted, AnteCtx, Mode, Outcome,
};

/// Only the fields the checks read. Go accepts text that is not UTF-8, for
/// example in a validator's moniker, and prost would refuse the whole message.
mod wire {
    use prost_types::Any;

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgExecuteContract {
        #[prost(bytes = "vec", tag = "1")]
        pub sender: Vec<u8>,
        #[prost(bytes = "vec", tag = "2")]
        pub contract: Vec<u8>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgGrant {
        #[prost(message, optional, tag = "3")]
        pub grant: Option<Grant>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct Grant {
        #[prost(message, optional, tag = "1")]
        pub authorization: Option<Any>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct GenericAuthorization {
        #[prost(bytes = "vec", tag = "1")]
        pub msg: Vec<u8>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgExec {
        #[prost(message, repeated, tag = "2")]
        pub msgs: Vec<Any>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgSubmitProposal {
        #[prost(message, repeated, tag = "1")]
        pub messages: Vec<Any>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgCreateValidator {
        #[prost(message, optional, tag = "2")]
        pub commission: Option<CommissionRates>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct CommissionRates {
        #[prost(string, tag = "1")]
        pub rate: String,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgEditValidator {
        #[prost(string, tag = "3")]
        pub commission_rate: String,
    }
}

const ETHEREUM_TX: &str = "/eth.evm.v1.MsgEthereumTx";
const AUTHZ_EXEC: &str = "/cosmos.authz.v1beta1.MsgExec";
const EXECUTE_CONTRACT: &str = "/cosmwasm.wasm.v1.MsgExecuteContract";
const MAX_NESTED_EXECS: usize = 2;

/// Checks a transaction, takes its fee, and raises the signers' sequences.
pub fn check_cosmos_tx(
    ctx: &AnteCtx,
    bank: &dyn Bank,
    store: &mut dyn KvWrite,
    tx: &DecodedTx,
) -> Outcome {
    // Until the transaction's own meter exists, Go reports the block's.
    let mut gas = TxGas::unbounded(u64::MAX);
    let mut outer_gas = None;
    let result = run(ctx, bank, store, tx, &mut gas, &mut outer_gas).map_err(
        |e| match e {
            // The count stops here when it overflows, and then Go panics.
            Error::Node(nibiru_node_types::Error::OutOfGas {
                used: u64::MAX,
                ..
            }) => sdk::panicked("gas overflow"),
            Error::Node(nibiru_node_types::Error::OutOfGas { used, limit }) => {
                // Go reports the meter from before the simulation limit.
                if let Some(outer) = outer_gas.take() {
                    gas = outer;
                }
                sdk::out_of_gas(format!(
                    "out of gas; gasWanted: {limit}, gasUsed: {used}"
                ))
            }
            e => e,
        },
    );
    if matches!(result, Err(Error::Abci { code: 111222, .. })) {
        gas = TxGas::unbounded(0); // Go loses the meter when it recovers a panic.
    }
    Outcome { gas, result }
}

fn run(
    ctx: &AnteCtx,
    bank: &dyn Bank,
    store: &mut dyn KvWrite,
    tx: &DecodedTx,
    gas: &mut TxGas,
    outer_gas: &mut Option<TxGas>,
) -> Result<Admitted> {
    let simulate = ctx.mode == Mode::Simulate;
    let height = ctx.block.height;
    let mut admitted = Admitted::default();

    if tx.messages.iter().any(|m| m.type_url == ETHEREUM_TX) {
        return Err(sdk::invalid_type(
            "MsgEthereumTx needs to be contained within a tx with 'ExtensionOptionsEthereumTx' \
             option",
        ));
    }
    tx.messages.iter().try_for_each(guard_authz)?;

    // Go reads the gas limit here, before any check that a fee exists.
    let fee = tx
        .fee
        .as_ref()
        .ok_or_else(|| sdk::panicked("nil pointer dereference"))?;
    let gas_limit = fee.gas_limit;
    let unmetered = simulate || height == 0;
    *gas = if unmetered {
        TxGas::unbounded(u64::MAX)
    } else {
        TxGas::finite(gas_limit)
    };
    if ctx.block_max_gas > 0 && gas_limit > ctx.block_max_gas as u64 {
        return Err(sdk::invalid_gas_limit(format!(
            "tx gas limit {gas_limit} exceeds block max gas {}",
            ctx.block_max_gas
        )));
    }

    let sudo = sudo_contract(store)?;
    let zero_gas =
        is_zero_gas(&GasKv::new(store, gas), sudo.as_deref(), &tx.messages)?;
    if simulate && ctx.block_max_gas > 0 {
        *outer_gas = Some(*gas);
    }
    if zero_gas {
        *gas = TxGas::fixed(0);
    }
    if simulate && ctx.block_max_gas > 0 {
        *gas = TxGas::finite(ctx.block_max_gas as u64);
    }
    // Simulation replaces the zero-gas meter above, and then charges the fee.
    admitted.zero_gas = *gas == TxGas::fixed(0);

    let mut kv = GasKv::new(store, gas);
    if !simulate {
        admitted.tx_counter = next_tx_counter(&mut kv, height)?;
    }
    if ctx.mode != Mode::Recheck {
        tx.validate_basic()?;
    }
    check_contract_json(&tx.messages)?;
    let granter = match fee.granter.as_str() {
        "" => None,
        text => Some(parse_bech32_address(text).map_err(sdk::panicked)?),
    };
    if let Some(granter) = &granter {
        reject_quarantined(ctx.block, granter)?;
    }
    tx.messages
        .iter()
        .try_for_each(|m| guard_quarantine(ctx, m))?;

    let mut height_to_enter = height;
    if ctx.mode == Mode::Check || ctx.mode == Mode::Recheck {
        height_to_enter = height.max(ctx.last_committed_height + 1);
    }
    if tx.timeout_height > 0 && height_to_enter > tx.timeout_height {
        return Err(sdk::tx_timeout_height(format!(
            "block height: {height_to_enter}, timeout height: {}",
            tx.timeout_height
        )));
    }
    if !tx.memo.is_empty() {
        let max = auth_params(&kv)?.max_memo_characters;
        if tx.memo.len() as u64 > max {
            return Err(sdk::memo_too_large(format!(
                "maximum number of characters is {max} but received {} characters",
                tx.memo.len()
            )));
        }
    }
    tx.messages.iter().try_for_each(guard_commission)?;

    let params = auth_params(&kv)?;
    // Go's products wrap around.
    kv.consume(
        params
            .tx_size_cost_per_byte
            .wrapping_mul(ctx.tx_bytes.len() as u64),
    )?;
    if simulate {
        let signatures = tx.signatures()?;
        for (i, signer) in tx.signers()?.iter().enumerate() {
            let signed = signatures
                .get(i)
                .and_then(|s| s.data.as_ref())
                .is_some_and(is_complete);
            if !signed {
                let size =
                    simulated_signature_size(&kv, signer, params.tx_sig_limit)?;
                kv.consume(params.tx_size_cost_per_byte.wrapping_mul(size))?;
            }
        }
    }

    if !admitted.zero_gas {
        if !simulate && height > 0 && gas_limit == 0 {
            return Err(sdk::invalid_gas_limit("must provide positive gas"));
        }
        let coins = fee_coins(fee)?;
        if !simulate {
            if ctx.mode != Mode::Deliver {
                check_min_gas_prices(ctx.min_gas_prices, &coins, gas_limit)?;
            }
            if gas_limit == 0 && !coins.is_empty() {
                return Err(sdk::panicked("division by zero"));
            }
            admitted.priority = cosmos_priority(&coins, gas_limit);
        }
        let payer = tx.fee_payer()?;
        if granter.is_some() {
            return Err(sdk::invalid_request("fee grants are not enabled"));
        }
        admitted.events = deduct_fee(bank, &mut kv, &payer, &coins)?;
    }

    // Keys: an account learns its key from its first transaction.
    // Go panics when it reaches a key or signature that has no signer. A
    // recheck reads the signers' addresses only here, after the fee.
    let signers = tx.signers()?;
    let signer_at = |i: usize| {
        signers
            .get(i)
            .ok_or_else(|| sdk::panicked("index out of range"))
    };
    for (i, info) in tx.signer_infos.iter().enumerate() {
        let key = match &info.public_key {
            Some(key) => key.clone(),
            None if simulate => simulated_key(),
            None => continue,
        };
        let signer = signer_at(i)?;
        if !simulate && address(&key)? != *signer {
            return Err(sdk::invalid_pubkey(format!(
                "pubKey does not match signer address {} with signer index: {i}",
                bech32_address(signer)
            )));
        }
        let mut account = signer_account(&kv, signer)?;
        if account.base().pub_key.is_none() {
            let AnyMsg { type_url, value } = key.to_any();
            account.base_mut().pub_key =
                Some(prost_types::Any { type_url, value });
            Accounts::set(&mut kv, signer, &account)?;
        }
    }
    // A malformed multisignature fails here, after the fee and the key writes.
    let signatures = tx.signatures()?;
    for (i, signature) in signatures.iter().enumerate() {
        let sequence =
            format!("{}/{}", bech32_address(signer_at(i)?), signature.sequence);
        admitted.events.push(tx_event("acc_seq", sequence));
        let data = signature
            .data
            .as_ref()
            .filter(|data| {
                !lacks_mode(tx.signer_infos[i].mode_info.as_ref(), data)
            })
            .ok_or_else(|| sdk::internal("got empty SignatureData"))?;
        for bytes in signature_bytes(data) {
            admitted
                .events
                .push(tx_event("signature", BASE64_STANDARD.encode(bytes)));
        }
    }

    let limit = auth_params(&kv)?.tx_sig_limit;
    let mut count = 0;
    for info in &tx.signer_infos {
        count += info.public_key.as_ref().map_or(1, count_keys);
        if count > limit {
            return Err(sdk::too_many_signatures(format!(
                "signatures: {count}, limit: {limit}"
            )));
        }
    }

    let params = auth_params(&kv)?;
    for (signature, signer) in signatures.iter().zip(&signers) {
        let key = match account_key(&signer_account(&kv, signer)?)? {
            None if simulate => Some(simulated_key()),
            key => key,
        };
        let data = signature.data.as_ref();
        consume_signature_gas(&kv, key.as_ref(), data, &params, true)?;
    }

    if signatures.len() != signers.len() {
        return Err(sdk::unauthorized(format!(
            "invalid number of signer;  expected: {}, got {}",
            signers.len(),
            signatures.len()
        )));
    }
    // Go verifies large transactions again after each block.
    let verify =
        !simulate && (ctx.mode != Mode::Recheck || tx.messages.len() > 32);
    for (signature, signer) in signatures.iter().zip(&signers) {
        let account = signer_account(&kv, signer)?;
        let key = account_key(&account)?;
        if !simulate && key.is_none() {
            return Err(sdk::invalid_pubkey("pubkey on account is not set"));
        }
        let base = account.base();
        if signature.sequence != base.sequence {
            return Err(sdk::wrong_sequence(format!(
                "account sequence mismatch, expected {}, got {}",
                base.sequence, signature.sequence
            )));
        }
        let signer_data = SignerData {
            address: base.address.clone(),
            chain_id: ctx.block.chain_id.clone(),
            account_number: if height == 0 { 0 } else { base.account_number },
            sequence: base.sequence,
            public_key: key.clone(),
        };
        if verify {
            check_signature(
                tx,
                &signer_data,
                key.as_ref(),
                signature.data.as_ref(),
            )?;
        }
    }

    for signer in &signers {
        let mut account = signer_account(&kv, signer)?;
        account.base_mut().sequence += 1;
        Accounts::set(&mut kv, signer, &account)?;
    }

    let block_limit = ctx.block_gas_limit();
    if gas_limit > block_limit {
        return Err(sdk::out_of_gas(format!(
            "tx gas ({gas_limit}) exceeds block gas limit ({block_limit})"
        )));
    }
    Ok(admitted)
}

/// Parses a message whose bytes the transaction decoder already accepted.
fn parse<M: Message + Default>(bytes: &[u8]) -> Result<M> {
    M::decode(bytes).map_err(|e| sdk::tx_decode(e.to_string()))
}

fn nested(messages: Vec<prost_types::Any>) -> Vec<AnyMsg> {
    messages
        .into_iter()
        .map(|m| AnyMsg {
            type_url: m.type_url,
            value: m.value.to_vec(),
        })
        .collect()
}

/// Ethereum transactions authenticate themselves, so no grant may cover them
/// and none may hide inside an exec.
fn guard_authz(message: &AnyMsg) -> Result<()> {
    if message.type_url == "/cosmos.authz.v1beta1.MsgGrant" {
        let authorization = parse::<wire::MsgGrant>(&message.value)?
            .grant
            .and_then(|g| g.authorization)
            .ok_or_else(|| {
                sdk::invalid_type("grant authorization is missing")
            })?;
        if authorization.type_url == "/cosmos.authz.v1beta1.GenericAuthorization"
            && parse::<wire::GenericAuthorization>(&authorization.value)?.msg
                == ETHEREUM_TX.as_bytes()
        {
            return Err(sdk::not_supported(format!(
                "authz grant generic for msg type {ETHEREUM_TX} is not allowed"
            )));
        }
    }
    guard_exec(message, 0)
}

fn guard_exec(message: &AnyMsg, depth: usize) -> Result<()> {
    if message.type_url != AUTHZ_EXEC {
        return Ok(());
    }
    if depth >= MAX_NESTED_EXECS {
        return Err(sdk::invalid_type(format!(
            "exceeded max nested message depth: {MAX_NESTED_EXECS}"
        )));
    }
    for inner in nested(parse::<wire::MsgExec>(&message.value)?.msgs) {
        if inner.type_url == ETHEREUM_TX {
            return Err(sdk::invalid_type(
                "MsgEthereumTx needs to be contained within a tx with \
                 'ExtensionOptionsEthereumTx' option",
            ));
        }
        guard_exec(&inner, depth + 1)?;
    }
    Ok(())
}

/// Also checks the granters inside an exec. `guard_authz` ran first and bounds
/// the depth.
fn guard_quarantine(ctx: &AnteCtx, message: &AnyMsg) -> Result<()> {
    for signer in message_signers(message)? {
        reject_quarantined(ctx.block, &signer)?;
    }
    if message.type_url == AUTHZ_EXEC {
        let inner = nested(parse::<wire::MsgExec>(&message.value)?.msgs);
        inner.iter().try_for_each(|m| guard_quarantine(ctx, m))?;
    }
    Ok(())
}

/// Validators may charge at most 25%.
fn guard_commission(message: &AnyMsg) -> Result<()> {
    const MAX_E18: u64 = 250_000_000_000_000_000;
    let rate = match message.type_url.as_str() {
        "/cosmos.staking.v1beta1.MsgCreateValidator" => {
            parse::<wire::MsgCreateValidator>(&message.value)?
                .commission
                .unwrap_or_default()
                .rate
        }
        "/cosmos.staking.v1beta1.MsgEditValidator" => {
            parse::<wire::MsgEditValidator>(&message.value)?.commission_rate
        }
        _ => return Ok(()),
    };
    if rate.is_empty() || rate.starts_with('-') {
        return Ok(());
    }
    // The field holds the rate times 10^18.
    if rate
        .parse::<U256>()
        .is_ok_and(|rate| rate <= U256::from(MAX_E18))
    {
        return Ok(());
    }
    Err(Error::Abci {
        codespace: "ante-nibiru",
        code: 3,
        log: format!("got ({rate} / 10^18), max rate is (0.25): validator commission rate is above max"),
    })
}

/// The last occurrence of a length-delimited field, empty when absent.
fn bytes_field(mut message: &[u8], field: u32) -> Result<Vec<u8>> {
    use prost::encoding::{bytes, decode_key, skip_field, DecodeContext};
    let mut value = vec![];
    let bad = |e: prost::DecodeError| sdk::tx_decode(e.to_string());
    while !message.is_empty() {
        let (tag, wire) = decode_key(&mut message).map_err(bad)?;
        if tag == field {
            bytes::merge(
                wire,
                &mut value,
                &mut message,
                DecodeContext::default(),
            )
            .map_err(bad)?;
        } else {
            skip_field(wire, tag, &mut message, DecodeContext::default())
                .map_err(bad)?;
        }
    }
    Ok(value)
}

/// Checks every contract message, also inside execs and proposals. Uses a list
/// because proposals can nest as deep as the sender likes.
fn check_contract_json(messages: &[AnyMsg]) -> Result<()> {
    let mut pending: Vec<AnyMsg> = messages.iter().rev().cloned().collect();
    while let Some(message) = pending.pop() {
        let bytes = &message.value;
        let json_field = match message.type_url.as_str() {
            EXECUTE_CONTRACT | "/cosmwasm.wasm.v1.MsgSudoContract" => 3,
            "/cosmwasm.wasm.v1.MsgMigrateContract" => 4,
            "/cosmwasm.wasm.v1.MsgInstantiateContract"
            | "/cosmwasm.wasm.v1.MsgInstantiateContract2"
            | "/cosmwasm.wasm.v1.MsgStoreAndMigrateContract" => 5,
            "/cosmwasm.wasm.v1.MsgStoreAndInstantiateContract" => 8,
            AUTHZ_EXEC => {
                pending.extend(
                    nested(parse::<wire::MsgExec>(bytes)?.msgs)
                        .into_iter()
                        .rev(),
                );
                continue;
            }
            "/cosmos.gov.v1.MsgSubmitProposal" => {
                let inner =
                    nested(parse::<wire::MsgSubmitProposal>(bytes)?.messages);
                pending.extend(inner.into_iter().rev());
                continue;
            }
            _ => continue,
        };
        validate_contract_json(&bytes_field(bytes, json_field)?)?;
    }
    Ok(())
}

/// Whether a listed sender only calls listed contracts.
fn is_zero_gas(
    store: &dyn KvRead,
    sudo: Option<&[u8]>,
    messages: &[AnyMsg],
) -> Result<bool> {
    let actors = zero_gas_actors(store, sudo)?;
    let Some(first) = messages.first() else {
        return Ok(false);
    };
    if actors.senders.is_empty() || actors.contracts.is_empty() {
        return Ok(false);
    }
    // Go compares the sender's address, which a message may write in capitals,
    // but a contract as the message writes it.
    let signers = message_signers(first)?;
    let sender = signers.first().map(|s| bech32_address(s));
    if !sender.is_some_and(|s| actors.senders.contains(&s))
        || messages.iter().any(|m| m.type_url != EXECUTE_CONTRACT)
    {
        return Ok(false);
    }
    for message in messages {
        let call = parse::<wire::MsgExecuteContract>(&message.value)?;
        if !actors
            .contracts
            .iter()
            .any(|c| c.as_bytes() == call.contract)
        {
            return Ok(false);
        }
    }
    Ok(true)
}

/// Counts this block's transactions in the Wasm store and returns the number
/// before this one.
fn next_tx_counter(store: &mut dyn KvWrite, height: u64) -> Result<u32> {
    let key = store_key("wasm", &[0x08]);
    let count = match store.get(&key)?.as_deref() {
        Some([at @ .., a, b, c, d]) if at == height.to_be_bytes() => {
            u32::from_be_bytes([*a, *b, *c, *d])
        }
        _ => 0,
    };
    store.set(
        &key,
        &[&height.to_be_bytes()[..], &(count + 1).to_be_bytes()].concat(),
    )?;
    Ok(count)
}

fn auth_params(store: &dyn KvRead) -> Result<Params> {
    let bytes = store.get(&store_key("acc", &[0x00]))?.unwrap_or_default();
    Params::decode(bytes.as_slice()).map_err(|e| {
        Error::Node(nibiru_node_types::Error::Store(format!("auth params: {e}")))
    })
}

fn signer_account(store: &dyn KvRead, address: &[u8]) -> Result<Account> {
    Accounts::get(store, address)?.ok_or_else(|| {
        sdk::unknown_address(format!(
            "account {} does not exist",
            bech32_address(address)
        ))
    })
}

fn account_key(account: &Account) -> Result<Option<PubKey>> {
    let Some(any) = &account.base().pub_key else {
        return Ok(None);
    };
    let any = AnyMsg {
        type_url: any.type_url.clone(),
        value: any.value.clone(),
    };
    PubKey::from_any(&any).map(Some).map_err(|e| {
        Error::Node(nibiru_node_types::Error::Store(format!(
            "account public key: {}",
            e.msg
        )))
    })
}

fn fee_coins(fee: &nibiru_node_tx::Fee) -> Result<Vec<Coin>> {
    fee.amount
        .iter()
        .map(|c| match c.amount {
            Some(amount) if !amount.negative => {
                Ok(Coin::new(c.denom.clone(), amount.abs))
            }
            _ => Err(sdk::insufficient_fee("invalid fee provided")),
        })
        .collect()
}

fn tx_event(key: &str, value: String) -> Event {
    Event {
        kind: "tx".into(),
        attributes: vec![(key.into(), value)],
    }
}

/// Every signature inside `data`, and after each multisig its signatures
/// joined into one message, for clients that search by signature.
fn signature_bytes(data: &SignatureData) -> Vec<Vec<u8>> {
    match data {
        SignatureData::Single { signature, .. } => vec![signature.clone()],
        SignatureData::Multi { signatures, .. } => {
            #[derive(Clone, PartialEq, Message)]
            struct MultiSignature {
                #[prost(bytes = "vec", repeated, tag = "1")]
                signatures: Vec<Vec<u8>>,
            }
            let mut all: Vec<_> =
                signatures.iter().flat_map(signature_bytes).collect();
            all.push(
                MultiSignature {
                    signatures: all.clone(),
                }
                .encode_to_vec(),
            );
            all
        }
    }
}

/// Whether a multisig holds more signatures than sign modes. The decoder fills
/// in empty ones, which look like a signature with mode zero.
fn lacks_mode(mode: Option<&ModeInfo>, data: &SignatureData) -> bool {
    match (mode, data) {
        (
            Some(ModeInfo::Multi { modes, .. }),
            SignatureData::Multi { signatures, .. },
        ) => {
            modes.len() < signatures.len()
                || modes
                    .iter()
                    .zip(signatures)
                    .any(|(m, s)| lacks_mode(Some(m), s))
        }
        _ => false,
    }
}

fn is_complete(data: &SignatureData) -> bool {
    match data {
        SignatureData::Single { signature, .. } => !signature.is_empty(),
        SignatureData::Multi { signatures, .. } => {
            !signatures.is_empty() && signatures.iter().all(is_complete)
        }
    }
}

fn only_amino(data: &SignatureData) -> bool {
    match data {
        SignatureData::Single { mode, .. } => *mode == SignMode::LegacyAminoJson,
        SignatureData::Multi { signatures, .. } => {
            signatures.iter().all(only_amino)
        }
    }
}

fn count_keys(key: &PubKey) -> u64 {
    match key {
        PubKey::Multisig { keys, .. } => keys.iter().map(count_keys).sum(),
        _ => 1,
    }
}

/// Stands in for a signer whose key is unknown during gas estimation.
fn simulated_key() -> PubKey {
    const KEY: [u8; 33] = [
        0x03, 0x5A, 0xD6, 0x81, 0x0A, 0x47, 0xF0, 0x73, 0x55, 0x3F, 0xF3, 0x0D,
        0x2F, 0xCC, 0x7E, 0x0D, 0x3B, 0x1C, 0x0B, 0x74, 0xB6, 0x1A, 0x1A, 0xAA,
        0x25, 0x82, 0x34, 0x40, 0x37, 0x15, 0x1E, 0x14, 0x3A,
    ];
    PubKey::Secp256k1(KEY.to_vec())
}

/// The bytes a missing signature will add to the transaction, by the size of
/// the old amino `StdSignature`.
fn simulated_signature_size(
    store: &dyn KvRead,
    signer: &[u8],
    sig_limit: u64,
) -> Result<u64> {
    let key = match Accounts::get(store, signer)? {
        Some(account) => account_key(&account)?,
        None => None,
    };
    let key = key.unwrap_or_else(simulated_key);
    // Only the length counts, so any four bytes do for the prefix.
    let encoded = amino_bytes(&key, &[0; 4])?.len() as u64;
    let field =
        |len: u64| 1 + prost::length_delimiter_len(len as usize) as u64 + len;
    let size = field(encoded) + field(64) + 6;
    Ok(if matches!(key, PubKey::Multisig { .. }) {
        size.wrapping_mul(sig_limit)
    } else {
        size
    })
}

/// Charges for verification by key type. `outer` keys may be Ethereum keys;
/// keys inside a multisig may not.
fn consume_signature_gas(
    kv: &GasKv,
    key: Option<&PubKey>,
    data: Option<&SignatureData>,
    params: &Params,
    outer: bool,
) -> Result<()> {
    match key {
        Some(PubKey::Ed25519(_)) => {
            kv.consume(params.sig_verify_cost_ed25519)?;
            Err(sdk::invalid_pubkey("ED25519 public keys are unsupported"))
        }
        Some(PubKey::Secp256k1(_)) => {
            Ok(kv.consume(params.sig_verify_cost_secp256k1)?)
        }
        Some(PubKey::EthSecp256k1(_)) if outer => {
            Ok(kv.consume(params.sig_verify_cost_secp256k1)?)
        }
        Some(PubKey::Secp256r1(_)) => {
            Ok(kv.consume(params.sig_verify_cost_secp256k1 / 2)?)
        }
        Some(PubKey::Multisig { keys, .. }) => {
            let Some(SignatureData::Multi {
                bit_array,
                signatures,
            }) = data
            else {
                return Err(sdk::internal("expected a multisignature"));
            };
            for (signature, i) in set_bits(bit_array).enumerate() {
                let (Some(key), Some(data)) =
                    (keys.get(i?), signatures.get(signature))
                else {
                    return Err(sdk::panicked("index out of range"));
                };
                consume_signature_gas(kv, Some(key), Some(data), params, false)?;
            }
            Ok(())
        }
        Some(PubKey::EthSecp256k1(_) | PubKey::Other { .. }) | None => {
            Err(sdk::invalid_pubkey("unrecognized public key type"))
        }
    }
}

/// Refuses a signer unless a key and a signature are there and match.
fn check_signature(
    tx: &DecodedTx,
    signer: &SignerData,
    key: Option<&PubKey>,
    data: Option<&SignatureData>,
) -> Result<()> {
    if let (Some(key), Some(data)) = (key, data) {
        if verify_signature(tx, signer, key, data)? {
            return Ok(());
        }
    }
    let sequence = match data {
        Some(data) if only_amino(data) => {
            format!(", sequence ({})", signer.sequence)
        }
        _ => String::new(),
    };
    Err(sdk::unauthorized(format!(
        "signature verification failed; please verify account number ({}){sequence} and \
         chain-id ({})",
        signer.account_number, signer.chain_id
    )))
}

/// An error is a Go panic, which has its own result code. A message without
/// amino sign bytes causes one.
fn verify_signature(
    tx: &DecodedTx,
    signer: &SignerData,
    key: &PubKey,
    data: &SignatureData,
) -> Result<bool> {
    match (key, data) {
        (
            PubKey::Multisig {
                threshold, keys, ..
            },
            SignatureData::Multi {
                bit_array,
                signatures,
            },
        ) => {
            let threshold = *threshold as usize;
            let set = set_bits(bit_array).collect::<Result<Vec<_>>>()?;
            // More signatures than set bits is fine: Go ignores the rest.
            if bit_count(bit_array) != keys.len() as i64
                || !(threshold..=keys.len()).contains(&signatures.len())
                || set.len() < threshold
                || set.len() > signatures.len()
            {
                return Ok(false);
            }
            for (i, signature) in set.into_iter().zip(signatures) {
                if !verify_signature(tx, signer, &keys[i], signature)? {
                    return Ok(false);
                }
            }
            Ok(true)
        }
        (key, SignatureData::Single { mode, signature }) => {
            match tx.sign_bytes(*mode, signer) {
                Ok(message) => Ok(verify_single(key, &message, signature)),
                Err(e) if e.code == 111222 => Err(e.into()),
                Err(_) => Ok(false),
            }
        }
        _ => Ok(false),
    }
}

/// `CompactBitArray.Count`, negative when Go's is.
fn bit_count(bits: &BitArray) -> i64 {
    let len = bits.elems.len() as i64;
    match bits.extra_bits_stored {
        0 => len * 8,
        extra => (len - 1) * 8 + i64::from(extra),
    }
}

/// Indexes of the set bits. When the count exceeds the bytes, an error follows
/// the last byte, where Go panics. Callers must stop there.
fn set_bits(bits: &BitArray) -> impl Iterator<Item = Result<usize>> + '_ {
    let count = usize::try_from(bit_count(bits)).unwrap_or(0);
    (0..count).filter_map(|i| match bits.elems.get(i / 8) {
        Some(byte) => (byte >> (7 - i % 8) & 1 == 1).then_some(Ok(i)),
        None => Some(Err(sdk::panicked("index out of range"))),
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_missing_key_or_signature_is_refused() {
        let file: serde_json::Value =
            serde_json::from_str(include_str!("../testdata/ante.json")).unwrap();
        let send = &file["vectors"][0];
        let tx = nibiru_node_tx::decode(
            &hex::decode(send["tx"].as_str().unwrap()).unwrap(),
        );
        let tx = tx.unwrap();
        let signatures = tx.signatures().unwrap();
        let (key, data) = (
            signatures[0].public_key.as_ref(),
            signatures[0].data.as_ref(),
        );
        assert!(key.is_some() && data.is_some());
        let signer = SignerData::default();
        for (key, data) in [(key, None), (None, data), (None, None)] {
            let err = check_signature(&tx, &signer, key, data).unwrap_err();
            assert!(
                matches!(
                    err,
                    Error::Abci {
                        codespace: "sdk",
                        code: 4,
                        ..
                    }
                ),
                "{err}"
            );
        }
    }
}
