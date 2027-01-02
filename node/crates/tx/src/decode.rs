//! `DefaultTxDecoder` and the stateless checks Go runs on a decoded
//! transaction before and during the ante handler.

use nibiru_node_types::AnyMsg;

use crate::address::{parse_bech32, to_bech32, ACCOUNT, VALIDATOR};
use crate::error::*;
use crate::message::{check, Message, Val};
use crate::schema::schema;
use crate::types::*;
use crate::wire::*;
use crate::{amino, number};

const MAX_GAS_WANTED: u64 = i64::MAX as u64;

/// Decodes the bytes of one transaction. Every failure is Go's `ErrTxDecode`.
pub fn decode(tx: &[u8]) -> Result<DecodedTx> {
    decode_inner(tx).map_err(tx_decode)
}

fn decode_inner(tx: &[u8]) -> Res<DecodedTx> {
    check_raw_order(tx)?;
    let raw = strict("cosmos.tx.v1beta1.TxRaw", tx)?;
    let (body_bytes, auth_info_bytes) =
        (raw.bytes(1).to_vec(), raw.bytes(2).to_vec());

    let body_type = schema().message("cosmos.tx.v1beta1.TxBody");
    let has_unknown_non_criticals = check(body_type, &body_bytes, true, 0)?;
    let body = Message::decode(body_type, &body_bytes, 0)?;
    body.unpack(0)?;
    let auth = strict("cosmos.tx.v1beta1.AuthInfo", &auth_info_bytes)?;

    Ok(DecodedTx {
        signatures: byte_list(&raw, 3),
        messages: anys(&body, 1),
        memo: body.bytes(2).to_vec(),
        timeout_height: body.num(3),
        extension_options: anys(&body, 1023),
        non_critical_extension_options: anys(&body, 2047),
        has_unknown_non_criticals,
        signer_infos: auth.msgs(1).map(signer_info).collect::<Res<_>>()?,
        fee: auth.msg(2).map(|f| Fee {
            amount: coins(f, 1),
            gas_limit: f.num(2),
            payer: f.text(3),
            granter: f.text(4),
        }),
        tip: auth.msg(3).map(|t| Tip {
            amount: coins(t, 1),
            tipper: t.text(2),
        }),
        body_bytes,
        auth_info_bytes,
    })
}

/// Decodes a message in which no unknown field is allowed.
fn strict(name: &str, b: &[u8]) -> Res<Message> {
    let ty = schema().message(name);
    check(ty, b, false, 0)?;
    let m = Message::decode(ty, b, 0)?;
    m.unpack(0)?;
    Ok(m)
}

/// The parts of ADR-027 that Go enforces on `TxRaw`: fields in ascending order
/// and length prefixes as short as possible.
fn check_raw_order(mut b: &[u8]) -> Res<()> {
    let mut last = 0;
    while !b.is_empty() {
        let (num, wire, n) = consume_tag(b)?;
        if wire != BYTES {
            return Err(format!("expected {BYTES} wire type, got {wire}"));
        }
        if num < last {
            return Err(format!("field {num} comes after field {last}"));
        }
        last = num;
        let (len, prefix) = consume_varint(&b[n..])?;
        let mut shortest = vec![];
        put_varint(&mut shortest, len);
        if shortest.len() != prefix {
            return Err(format!(
                "length prefix of field {num} is not as short as possible"
            ));
        }
        b = &b[n + consume_bytes(&b[n..])?.1..];
    }
    Ok(())
}

fn byte_list(m: &Message, num: u32) -> Vec<Vec<u8>> {
    let items = m.list(num).iter();
    items
        .filter_map(|v| {
            if let Val::Bytes(b) = v {
                Some(b.clone())
            } else {
                None
            }
        })
        .collect()
}

fn anys(m: &Message, num: u32) -> Vec<AnyMsg> {
    m.msgs(num).map(any_msg).collect()
}

fn coins(m: &Message, num: u32) -> Vec<Coin> {
    let coin = |c: &Message| Coin {
        denom: c.text(1),
        amount: number::parse_int(c.bytes(2)),
    };
    m.msgs(num).map(coin).collect()
}

fn signer_info(m: &Message) -> Res<SignerInfo> {
    let public_key = m.msg(1).filter(|any| !any.bytes(1).is_empty());
    Ok(SignerInfo {
        public_key: public_key.map(|k| read_key(&any_msg(k))).transpose()?,
        mode_info: m.msg(2).map(mode_info),
        sequence: m.num(3),
    })
}

fn any_msg(any: &Message) -> AnyMsg {
    AnyMsg {
        type_url: any.text(1),
        value: any.bytes(2).to_vec(),
    }
}

fn key_message(any: &AnyMsg) -> Res<Message> {
    let url = &any.type_url;
    if !schema().interfaces["cosmos.crypto.PubKey"].contains(url) {
        return Err(format!("{url} is not a public key"));
    }
    Message::decode(schema().message(&url[1..]), &any.value, 0)
}

fn read_key(any: &AnyMsg) -> Res<PubKey> {
    let key = &key_message(any)?;
    let bytes = || key.bytes(1).to_vec();
    Ok(match &*key.ty.name {
        "cosmos.crypto.secp256k1.PubKey" => PubKey::Secp256k1(bytes()),
        "cosmos.crypto.secp256r1.PubKey" => PubKey::Secp256r1(bytes()),
        "cosmos.crypto.ed25519.PubKey" => PubKey::Ed25519(bytes()),
        "ethermint.crypto.v1.ethsecp256k1.PubKey" => {
            PubKey::EthSecp256k1(bytes())
        }
        "cosmos.crypto.multisig.LegacyAminoPubKey" => {
            let sent = anys(key, 2);
            PubKey::Multisig {
                threshold: key.num(1) as u32,
                keys: sent.iter().map(read_key).collect::<Res<_>>()?,
                sent,
            }
        }
        // `cosmos.auth.v1beta1.ModuleCredential`, the only other type.
        _ => {
            let mut value = vec![];
            put_nonempty(&mut value, 1, key.bytes(1));
            for derivation in byte_list(key, 2) {
                put_bytes(&mut value, 2, &derivation);
            }
            PubKey::Other(AnyMsg {
                type_url: any.type_url.clone(),
                value,
            })
        }
    })
}

impl PubKey {
    /// Reads a key as an account stores it.
    pub fn from_any(any: &AnyMsg) -> Result<Self> {
        let checked = key_message(any).and_then(|key| key.unpack(0));
        checked.and_then(|()| read_key(any)).map_err(tx_decode)
    }

    /// The key as Go puts it in an account and in direct-aux sign bytes.
    pub fn to_any(&self) -> AnyMsg {
        let mut value = vec![];
        let (name, key) = match self {
            Self::Secp256k1(k) => ("cosmos.crypto.secp256k1.PubKey", k),
            Self::Secp256r1(k) => ("cosmos.crypto.secp256r1.PubKey", k),
            Self::Ed25519(k) => ("cosmos.crypto.ed25519.PubKey", k),
            Self::EthSecp256k1(k) => {
                ("ethermint.crypto.v1.ethsecp256k1.PubKey", k)
            }
            Self::Multisig {
                threshold, sent, ..
            } => {
                put_uint(&mut value, 1, u64::from(*threshold));
                sent.iter()
                    .for_each(|k| put_bytes(&mut value, 2, &encode_any(k)));
                ("cosmos.crypto.multisig.LegacyAminoPubKey", &vec![])
            }
            Self::Other(any) => return any.clone(),
        };
        put_nonempty(&mut value, 1, key);
        AnyMsg {
            type_url: format!("/{name}"),
            value,
        }
    }
}

fn encode_any(any: &AnyMsg) -> Vec<u8> {
    let mut out = vec![];
    put_nonempty(&mut out, 1, any.type_url.as_bytes());
    put_nonempty(&mut out, 2, &any.value);
    out
}

fn mode_info(m: &Message) -> ModeInfo {
    if let Some(single) = m.msg(1) {
        ModeInfo::Single(match single.num(1) as i32 {
            1 => SignMode::Direct,
            3 => SignMode::DirectAux,
            127 => SignMode::LegacyAminoJson,
            other => SignMode::Other(other),
        })
    } else if let Some(multi) = m.msg(2) {
        let bits = multi.msg(1);
        ModeInfo::Multi {
            bit_array: BitArray {
                extra_bits_stored: bits.map_or(0, |b| b.num(1) as u32),
                elems: bits.map_or(vec![], |b| b.bytes(2).to_vec()),
            },
            modes: multi.msgs(2).map(mode_info).collect(),
        }
    } else {
        ModeInfo::Unset
    }
}

/// The parts of a `MultiSignature`. Go reads this message with generated code
/// alone, which drops overflowing bits, and refuses every other field.
fn multi_signature(mut b: &[u8]) -> Res<Vec<Vec<u8>>> {
    let mut parts = vec![];
    while !b.is_empty() {
        let (tag, n) = lax_varint(b)?;
        if (tag >> 3) as i32 != 1 || tag as u8 & 7 != BYTES {
            return Err("unexpected field in MultiSignature".into());
        }
        let (len, prefix) = lax_varint(&b[n..])?;
        let rest = &b[n + prefix..];
        let len = usize::try_from(len).ok().filter(|len| *len <= rest.len());
        let (part, rest) =
            rest.split_at(len.ok_or("unexpected end of MultiSignature")?);
        parts.push(part.to_vec());
        b = rest;
    }
    Ok(parts)
}

fn signature_data(mode: &ModeInfo, signature: &[u8]) -> Result<SignatureData> {
    match mode {
        ModeInfo::Single(mode) => Ok(SignatureData::Single {
            mode: *mode,
            signature: signature.to_vec(),
        }),
        ModeInfo::Multi { bit_array, modes } => {
            let parts = multi_signature(signature).map_err(internal)?;
            // In order, because an earlier malformed part decides the code.
            let mut signatures = vec![];
            for (i, mode) in modes.iter().enumerate() {
                let part = parts.get(i).ok_or_else(|| {
                    panicked("fewer signatures than sign modes")
                })?;
                signatures.push(signature_data(mode, part)?);
            }
            // Go leaves a signature without a mode empty, and it never verifies.
            let empty = SignatureData::Single {
                mode: SignMode::Other(0),
                signature: vec![],
            };
            signatures.resize(parts.len(), empty);
            Ok(SignatureData::Multi {
                bit_array: bit_array.clone(),
                signatures,
            })
        }
        ModeInfo::Unset => Err(panicked("unexpected ModeInfo data type")),
    }
}

/// Reads a message as Go's `ProtoCodec.Unmarshal` does and returns it in strict
/// protobuf. It drops the bits of a number above 64, skips unknown fields,
/// keeps text that is not UTF-8, and checks the interface of each `Any`, which
/// keeps its value as sent. Read text from the result as bytes. It knows the
/// registered messages and the requests of all query services. Nesting stops
/// at 100 levels with an error.
pub fn canonical(type_name: &str, bytes: &[u8]) -> Result<Vec<u8>> {
    let ty = schema().find(type_name);
    let ty = ty.ok_or_else(|| format!("unknown message type {type_name}"));
    let read = |ty| {
        let m = Message::decode(ty, bytes, 0)?;
        m.unpack(0)?;
        m.encode()
    };
    ty.and_then(read).map_err(tx_decode)
}

/// The accounts that must sign a message, in order, as raw addresses. Go turns
/// a malformed address into an empty one for most messages, and panics for
/// the others.
pub fn message_signers(msg: &AnyMsg) -> Result<Vec<Vec<u8>>> {
    if msg.type_url == crate::eth::MSG_ETHEREUM_TX {
        return Ok(vec![MsgEthereumTx::decode(msg)?.own_sender()?.to_vec()]);
    }
    if !schema().interfaces["cosmos.base.v1beta1.Msg"].contains(&msg.type_url) {
        return Err(tx_decode(format!("{} is not a message", msg.type_url)));
    }
    let ty = schema().message(&msg.type_url[1..]);
    let m = Message::decode(ty, &msg.value, 0).map_err(tx_decode)?;
    let mut out: Vec<Vec<u8>> = vec![];
    for signer in &ty.signers {
        let (list, field) = signer.path.split_at(signer.path.len() - 1);
        // An absent field is an empty address, but an empty list has no signers.
        let parents = if list.is_empty() {
            vec![&m]
        } else {
            let found = m.at(list).into_iter();
            found
                .filter_map(|v| if let Val::Msg(m) = v { Some(m) } else { None })
                .collect()
        };
        for parent in parents {
            let prefix = if signer.validator { VALIDATOR } else { ACCOUNT };
            let address = match parse_bech32(&parent.text(field[0]), prefix) {
                Ok(address) => address,
                Err(e) if signer.panics => return Err(panicked(e.msg)),
                Err(_) => vec![],
            };
            // MsgCreateValidator names the same account twice.
            if !signer.validator || !out.contains(&address) {
                out.push(address);
            }
        }
    }
    Ok(out)
}

impl DecodedTx {
    /// `Tx.ValidateBasic`. The messages' own checks belong to their modules.
    pub fn validate_basic(&self) -> Result<()> {
        let fee = self.fee.as_ref().ok_or_else(|| internal("missing fee"))?;
        if fee.gas_limit > MAX_GAS_WANTED {
            return Err(invalid_request(format!(
                "invalid gas supplied: {}",
                fee.gas_limit
            )));
        }
        if fee
            .amount
            .iter()
            .any(|c| c.amount.is_none_or(|a| a.negative))
        {
            return Err(insufficient_fee("invalid fee provided"));
        }
        if !fee.payer.is_empty() {
            parse_bech32(&fee.payer, ACCOUNT)
                .map_err(|e| invalid_address(e.msg))?;
        }
        if self.signatures.is_empty() {
            return Err(no_signatures("no signatures supplied"));
        }
        let (want, got) = (self.signers()?.len(), self.signatures.len());
        if want != got {
            let msg =
                format!("wrong number of signers; expected {want}, got {got}");
            return Err(unauthorized(msg));
        }
        Ok(())
    }

    /// Every account that must sign: the messages' signers without duplicates,
    /// then the fee payer when it is not among them.
    pub fn signers(&self) -> Result<Vec<Vec<u8>>> {
        let mut out: Vec<Vec<u8>> = vec![];
        for msg in &self.messages {
            for signer in message_signers(msg)? {
                if !out.contains(&signer) {
                    out.push(signer);
                }
            }
        }
        let payer = &self
            .fee
            .as_ref()
            .ok_or_else(|| panicked("missing fee"))?
            .payer;
        // Go compares text, so an upper-case payer counts as another signer.
        if !payer.is_empty() && !out.iter().any(|s| to_bech32(s) == *payer) {
            out.push(parse_bech32(payer, ACCOUNT).map_err(|e| panicked(e.msg))?);
        }
        Ok(out)
    }

    /// The account that pays the fee: the named payer or the first signer.
    pub fn fee_payer(&self) -> Result<Vec<u8>> {
        match &self.fee {
            Some(fee) if !fee.payer.is_empty() => {
                parse_bech32(&fee.payer, ACCOUNT).map_err(|e| panicked(e.msg))
            }
            _ => {
                let first = self.signers()?.into_iter().next();
                first.ok_or_else(|| panicked("transaction has no signers"))
            }
        }
    }

    /// Pairs each signer info with its signature.
    pub fn signatures(&self) -> Result<Vec<Signature>> {
        let pair = |(i, info): (usize, &SignerInfo)| {
            let data = match &info.mode_info {
                None => None,
                Some(mode) => {
                    let signature = self
                        .signatures
                        .get(i)
                        .ok_or_else(|| panicked("missing signature"))?;
                    Some(signature_data(mode, signature)?)
                }
            };
            // Go leaves the sequence unset along with the data.
            let sequence = if data.is_some() { info.sequence } else { 0 };
            Ok(Signature {
                public_key: info.public_key.clone(),
                data,
                sequence,
            })
        };
        self.signer_infos.iter().enumerate().map(pair).collect()
    }

    /// The bytes a signer signs over in the given mode.
    pub fn sign_bytes(
        &self,
        mode: SignMode,
        signer: &SignerData,
    ) -> Result<Vec<u8>> {
        match mode {
            SignMode::Direct => {
                let mut doc = vec![];
                put_nonempty(&mut doc, 1, &self.body_bytes);
                put_nonempty(&mut doc, 2, &self.auth_info_bytes);
                put_nonempty(&mut doc, 3, signer.chain_id.as_bytes());
                put_uint(&mut doc, 4, signer.account_number);
                Ok(doc)
            }
            SignMode::DirectAux => self.aux_sign_bytes(signer),
            SignMode::LegacyAminoJson => amino::sign_bytes(self, signer),
            SignMode::Other(n) => {
                Err(internal(format!("can't verify sign mode {n}")))
            }
        }
    }

    fn aux_sign_bytes(&self, signer: &SignerData) -> Result<Vec<u8>> {
        let key = signer
            .public_key
            .as_ref()
            .ok_or_else(|| internal("missing public key"))?;
        if signer.address.is_empty() {
            return Err(invalid_request(
                "got empty address in SIGN_MODE_DIRECT_AUX handler",
            ));
        }
        if to_bech32(&self.fee_payer()?) == signer.address {
            return Err(unauthorized(
                "the fee payer cannot sign with SIGN_MODE_DIRECT_AUX",
            ));
        }
        let mut doc = vec![];
        put_nonempty(&mut doc, 1, &self.body_bytes);
        put_bytes(&mut doc, 2, &encode_any(&key.to_any()));
        put_nonempty(&mut doc, 3, signer.chain_id.as_bytes());
        put_uint(&mut doc, 4, signer.account_number);
        put_uint(&mut doc, 5, signer.sequence);
        // Go encodes the decoded tip again. Take it from the wire, because
        // `self.tip` has text with invalid bytes replaced.
        let auth = strict("cosmos.tx.v1beta1.AuthInfo", &self.auth_info_bytes);
        if let Some(tip) = auth.map_err(tx_decode)?.msg(3) {
            let mut out = vec![];
            for c in tip.msgs(1) {
                let mut coin = vec![];
                put_nonempty(&mut coin, 1, c.bytes(1));
                let amount = number::parse_int(c.bytes(2)).unwrap_or_default();
                put_bytes(&mut coin, 2, amount.to_string().as_bytes());
                put_bytes(&mut out, 1, &coin);
            }
            put_nonempty(&mut out, 2, tip.bytes(2));
            put_bytes(&mut doc, 6, &out);
        }
        Ok(doc)
    }
}

fn put_nonempty(out: &mut Vec<u8>, num: u32, value: &[u8]) {
    if !value.is_empty() {
        put_bytes(out, num, value);
    }
}
