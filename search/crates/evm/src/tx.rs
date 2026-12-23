//! Ethereum transactions carried in Cosmos transactions.

use k256::ecdsa::{RecoveryId, Signature, VerifyingKey};
use prost::Message;
use sha3::{Digest, Keccak256};

pub type Address = [u8; 20];
pub type Hash = [u8; 32];

pub fn keccak(bytes: &[u8]) -> Hash {
    Keccak256::digest(bytes).into()
}

/// Reads hex as geth's `HexToHash` and `HexToAddress` do: the prefix is
/// optional, decoding stops at the first bad digit, and the value is
/// right-aligned in `N` bytes.
pub fn hex_to<const N: usize>(s: &str) -> [u8; N] {
    let s = s
        .strip_prefix("0x")
        .or_else(|| s.strip_prefix("0X"))
        .unwrap_or(s);
    let mut digits =
        s.bytes().map(|b| (b as char).to_digit(16).map(|d| d as u8));
    let mut bytes = Vec::with_capacity(s.len() / 2 + 1);
    if s.len() % 2 == 1 {
        match digits.next().flatten() {
            Some(d) => bytes.push(d),
            None => return [0; N],
        }
    }
    while let (Some(Some(hi)), Some(Some(lo))) = (digits.next(), digits.next()) {
        bytes.push(hi << 4 | lo);
    }
    right_align(&bytes)
}

fn right_align<const N: usize>(bytes: &[u8]) -> [u8; N] {
    let mut out = [0; N];
    let n = bytes.len().min(N);
    out[N - n..].copy_from_slice(&bytes[bytes.len() - n..]);
    out
}

#[derive(Clone, PartialEq, Message)]
struct Any {
    #[prost(string, tag = "1")]
    type_url: String,
    #[prost(bytes = "vec", tag = "2")]
    value: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
struct TxRaw {
    #[prost(bytes = "vec", tag = "1")]
    body: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
struct TxBody {
    #[prost(message, repeated, tag = "1")]
    messages: Vec<Any>,
    #[prost(message, repeated, tag = "1023")]
    extension_options: Vec<Any>,
}

#[derive(Clone, PartialEq, Message)]
struct MsgEthereumTx {
    #[prost(message, optional, tag = "1")]
    data: Option<Any>,
    #[prost(string, tag = "3")]
    hash: String,
}

#[derive(Clone, PartialEq, Message)]
struct AccessTuple {
    #[prost(string, tag = "1")]
    address: String,
    #[prost(string, repeated, tag = "2")]
    storage_keys: Vec<String>,
}

#[derive(Clone, PartialEq, Message)]
struct LegacyTx {
    #[prost(uint64, tag = "1")]
    nonce: u64,
    #[prost(string, tag = "2")]
    gas_price: String,
    #[prost(uint64, tag = "3")]
    gas: u64,
    #[prost(string, tag = "4")]
    to: String,
    #[prost(string, tag = "5")]
    value: String,
    #[prost(bytes = "vec", tag = "6")]
    data: Vec<u8>,
    #[prost(bytes = "vec", tag = "7")]
    v: Vec<u8>,
    #[prost(bytes = "vec", tag = "8")]
    r: Vec<u8>,
    #[prost(bytes = "vec", tag = "9")]
    s: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
struct AccessListTx {
    #[prost(string, tag = "1")]
    chain_id: String,
    #[prost(uint64, tag = "2")]
    nonce: u64,
    #[prost(string, tag = "3")]
    gas_price: String,
    #[prost(uint64, tag = "4")]
    gas: u64,
    #[prost(string, tag = "5")]
    to: String,
    #[prost(string, tag = "6")]
    value: String,
    #[prost(bytes = "vec", tag = "7")]
    data: Vec<u8>,
    #[prost(message, repeated, tag = "8")]
    accesses: Vec<AccessTuple>,
    #[prost(bytes = "vec", tag = "9")]
    v: Vec<u8>,
    #[prost(bytes = "vec", tag = "10")]
    r: Vec<u8>,
    #[prost(bytes = "vec", tag = "11")]
    s: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
struct DynamicFeeTx {
    #[prost(string, tag = "1")]
    chain_id: String,
    #[prost(uint64, tag = "2")]
    nonce: u64,
    #[prost(string, tag = "3")]
    gas_tip_cap: String,
    #[prost(string, tag = "4")]
    gas_fee_cap: String,
    #[prost(uint64, tag = "5")]
    gas: u64,
    #[prost(string, tag = "6")]
    to: String,
    #[prost(string, tag = "7")]
    value: String,
    #[prost(bytes = "vec", tag = "8")]
    data: Vec<u8>,
    #[prost(message, repeated, tag = "9")]
    accesses: Vec<AccessTuple>,
    #[prost(bytes = "vec", tag = "10")]
    v: Vec<u8>,
    #[prost(bytes = "vec", tag = "11")]
    r: Vec<u8>,
    #[prost(bytes = "vec", tag = "12")]
    s: Vec<u8>,
}

/// Unsigned 256-bit number, big-endian.
pub type U256 = [u8; 32];

fn decimal(s: &str) -> Option<U256> {
    let mut out = [0u8; 32];
    for c in s.bytes() {
        let mut carry = u16::from(c.checked_sub(b'0').filter(|d| *d < 10)?);
        for byte in out.iter_mut().rev() {
            carry += u16::from(*byte) * 10;
            *byte = carry as u8;
            carry >>= 8;
        }
        if carry != 0 {
            return None;
        }
    }
    Some(out)
}

fn low_u64(n: &U256) -> Option<u64> {
    let (high, low) = n.split_at(24);
    high.iter()
        .all(|b| *b == 0)
        .then(|| u64::from_be_bytes(low.try_into().unwrap()))
}

/// Gas prices by transaction type.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Kind {
    Legacy { gas_price: U256 },
    AccessList { gas_price: U256 },
    DynamicFee { tip_cap: U256, fee_cap: U256 },
}

/// One `MsgEthereumTx`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct EthTx {
    /// The hash the message states, which is the key Go indexes it by.
    pub hash: Hash,
    pub kind: Kind,
    /// Zero for a legacy transaction, whose chain ID is part of `v`.
    pub chain_id: U256,
    pub nonce: u64,
    pub gas: u64,
    pub to: Option<Address>,
    pub value: U256,
    pub input: Vec<u8>,
    pub access_list: Vec<(Address, Vec<Hash>)>,
    pub v: U256,
    pub r: U256,
    pub s: U256,
}

const EXTENSION: &str = "/eth.evm.v1.ExtensionOptionsEthereumTx";

/// The Ethereum transactions in a Cosmos transaction. `None` means it is not
/// an Ethereum transaction or its bytes do not decode; Go skips both.
pub fn decode(tx_bytes: &[u8]) -> Option<Vec<EthTx>> {
    let raw = TxRaw::decode(tx_bytes).ok()?;
    let body = TxBody::decode(raw.body.as_slice()).ok()?;
    match body.extension_options.as_slice() {
        [option] if option.type_url == EXTENSION => {}
        _ => return None,
    }
    body.messages.iter().map(decode_msg).collect()
}

fn decode_msg(any: &Any) -> Option<EthTx> {
    if any.type_url != "/eth.evm.v1.MsgEthereumTx" {
        return None;
    }
    let msg = MsgEthereumTx::decode(any.value.as_slice()).ok()?;
    let data = msg.data?;
    let bytes = data.value.as_slice();
    let hash = hex_to(&msg.hash);
    let to = |s: &str| (!s.is_empty()).then(|| hex_to(s));
    let accesses = |list: &[AccessTuple]| {
        list.iter()
            .map(|a| {
                (
                    hex_to(&a.address),
                    a.storage_keys.iter().map(|k| hex_to(k)).collect(),
                )
            })
            .collect()
    };
    Some(match data.type_url.as_str() {
        "/eth.evm.v1.LegacyTx" => {
            let t = LegacyTx::decode(bytes).ok()?;
            EthTx {
                hash,
                kind: Kind::Legacy {
                    gas_price: decimal(&t.gas_price)?,
                },
                chain_id: [0; 32],
                nonce: t.nonce,
                gas: t.gas,
                to: to(&t.to),
                value: decimal(&t.value)?,
                input: t.data,
                access_list: vec![],
                v: right_align(&t.v),
                r: right_align(&t.r),
                s: right_align(&t.s),
            }
        }
        "/eth.evm.v1.AccessListTx" => {
            let t = AccessListTx::decode(bytes).ok()?;
            EthTx {
                hash,
                kind: Kind::AccessList {
                    gas_price: decimal(&t.gas_price)?,
                },
                chain_id: decimal(&t.chain_id)?,
                nonce: t.nonce,
                gas: t.gas,
                to: to(&t.to),
                value: decimal(&t.value)?,
                input: t.data,
                access_list: accesses(&t.accesses),
                v: right_align(&t.v),
                r: right_align(&t.r),
                s: right_align(&t.s),
            }
        }
        "/eth.evm.v1.DynamicFeeTx" => {
            let t = DynamicFeeTx::decode(bytes).ok()?;
            EthTx {
                hash,
                kind: Kind::DynamicFee {
                    tip_cap: decimal(&t.gas_tip_cap)?,
                    fee_cap: decimal(&t.gas_fee_cap)?,
                },
                chain_id: decimal(&t.chain_id)?,
                nonce: t.nonce,
                gas: t.gas,
                to: to(&t.to),
                value: decimal(&t.value)?,
                input: t.data,
                access_list: accesses(&t.accesses),
                v: right_align(&t.v),
                r: right_align(&t.r),
                s: right_align(&t.s),
            }
        }
        _ => return None,
    })
}

impl EthTx {
    pub fn type_id(&self) -> u8 {
        match self.kind {
            Kind::Legacy { .. } => 0,
            Kind::AccessList { .. } => 1,
            Kind::DynamicFee { .. } => 2,
        }
    }

    /// Chain ID and recovery bit of the signature. The chain ID is `None` for
    /// a legacy transaction without replay protection.
    fn replay_protection(&self) -> Option<(Option<U256>, u8)> {
        let v = low_u64(&self.v)?;
        match self.kind {
            Kind::Legacy { .. } => match v {
                27 | 28 => Some((None, (v - 27) as u8)),
                35.. => {
                    let id = right_align(&((v - 35) / 2).to_be_bytes());
                    Some((Some(id), ((v - 35) % 2) as u8))
                }
                _ => None,
            },
            _ => (v < 2).then_some((Some(self.chain_id), v as u8)),
        }
    }

    /// The bytes the sender signs. `chain_id` is that of a legacy transaction
    /// with replay protection; typed transactions carry their own.
    fn signing_payload(&self, chain_id: Option<&U256>) -> Vec<u8> {
        let mut out = Vec::new();
        match &self.kind {
            Kind::Legacy { gas_price } => {
                rlp_uint(&mut out, &self.nonce.to_be_bytes());
                rlp_uint(&mut out, gas_price);
            }
            Kind::AccessList { gas_price } => {
                rlp_uint(&mut out, &self.chain_id);
                rlp_uint(&mut out, &self.nonce.to_be_bytes());
                rlp_uint(&mut out, gas_price);
            }
            Kind::DynamicFee { tip_cap, fee_cap } => {
                rlp_uint(&mut out, &self.chain_id);
                rlp_uint(&mut out, &self.nonce.to_be_bytes());
                rlp_uint(&mut out, tip_cap);
                rlp_uint(&mut out, fee_cap);
            }
        }
        rlp_uint(&mut out, &self.gas.to_be_bytes());
        rlp_bytes(&mut out, self.to.as_ref().map_or(&[], |a| a.as_slice()));
        rlp_uint(&mut out, &self.value);
        rlp_bytes(&mut out, &self.input);
        let legacy = matches!(self.kind, Kind::Legacy { .. });
        if !legacy {
            let mut list = Vec::new();
            for (address, keys) in &self.access_list {
                let mut key_list = Vec::new();
                for key in keys {
                    rlp_bytes(&mut key_list, key);
                }
                let mut tuple = Vec::new();
                rlp_bytes(&mut tuple, address);
                rlp_list(&mut tuple, &key_list);
                rlp_list(&mut list, &tuple);
            }
            rlp_list(&mut out, &list);
        }
        if let (true, Some(id)) = (legacy, chain_id) {
            rlp_uint(&mut out, id);
            out.extend([0x80, 0x80]);
        }
        let mut envelope = Vec::with_capacity(out.len() + 10);
        if !legacy {
            envelope.push(self.type_id());
        }
        rlp_list(&mut envelope, &out);
        envelope
    }

    /// The signer, or `None` when the signature is invalid or made for
    /// another chain.
    pub fn sender(&self, eth_chain_id: u64) -> Option<Address> {
        let (chain_id, _) = self.replay_protection()?;
        if chain_id.is_some_and(|id| low_u64(&id) != Some(eth_chain_id)) {
            return None;
        }
        self.signer()
    }

    /// The signer on whatever chain the transaction names.
    pub fn signer(&self) -> Option<Address> {
        let (chain_id, parity) = self.replay_protection()?;
        let digest = keccak(&self.signing_payload(chain_id.as_ref()));
        let signature = Signature::from_scalars(self.r, self.s).ok()?;
        if signature.normalize_s().is_some() {
            return None; // geth rejects the high half of s
        }
        let id = RecoveryId::from_byte(parity)?;
        let key =
            VerifyingKey::recover_from_prehash(&digest, &signature, id).ok()?;
        let point = key.to_encoded_point(false);
        Some(right_align(&keccak(&point.as_bytes()[1..])))
    }

    /// Address of the contract this transaction creates.
    pub fn created_address(&self, from: &Address) -> Option<Address> {
        if self.to.is_some() {
            return None;
        }
        let mut fields = Vec::new();
        rlp_bytes(&mut fields, from);
        rlp_uint(&mut fields, &self.nonce.to_be_bytes());
        let mut list = Vec::new();
        rlp_list(&mut list, &fields);
        Some(right_align(&keccak(&list)))
    }
}

fn rlp_header(out: &mut Vec<u8>, base: u8, len: usize) {
    if len < 56 {
        out.push(base + len as u8);
    } else {
        let be = len.to_be_bytes();
        let digits = &be[be.iter().take_while(|b| **b == 0).count()..];
        out.push(base + 55 + digits.len() as u8);
        out.extend(digits);
    }
}

fn rlp_bytes(out: &mut Vec<u8>, bytes: &[u8]) {
    if !matches!(bytes, [b] if *b < 0x80) {
        rlp_header(out, 0x80, bytes.len());
    }
    out.extend(bytes);
}

fn rlp_uint(out: &mut Vec<u8>, be: &[u8]) {
    rlp_bytes(out, &be[be.iter().take_while(|b| **b == 0).count()..]);
}

fn rlp_list(out: &mut Vec<u8>, payload: &[u8]) {
    rlp_header(out, 0xc0, payload.len());
    out.extend(payload);
}

/// EIP-155 chain ID that Nibiru assigns to a Cosmos chain ID, as
/// `appconst.GetEthChainID` does.
pub fn eth_chain_id(chain_id: &str) -> u64 {
    match chain_id {
        "cataclysm-1" => 6900,
        "nibiru-testnet-1" => 7210,
        "nibiru-testnet-2" => 6911,
        "nibiru-testnet-3" => 6912,
        "nibiru-devnet-1" => 6920,
        "nibiru-devnet-2" => 6921,
        "nibiru-devnet-3" => 6922,
        "nibiru-localnet-1" => 6931,
        "nibiru-localnet-2" => 6932,
        "nibiru-localnet-3" => 6933,
        _ => 6930,
    }
}
