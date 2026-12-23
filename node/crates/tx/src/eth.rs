//! Ethereum transactions wrapped in `MsgEthereumTx`: stateless validation,
//! canonical hashes and sender recovery.

use k256::ecdsa::{RecoveryId, Signature as EcdsaSignature, VerifyingKey};
use nibiru_node_types::AnyMsg;
use sha3::{Digest, Keccak256};

use crate::address::{fit, from_hex, is_hex_address};
use crate::error::*;
use crate::message::{Message, Val};
use crate::number::parse_int;
use crate::schema::schema;
use crate::types::*;

pub(crate) const MSG_ETHEREUM_TX: &str = "/eth.evm.v1.MsgEthereumTx";
const ETHEREUM_OPTION: &str = "/eth.evm.v1.ExtensionOptionsEthereumTx";

pub(crate) fn keccak(b: &[u8]) -> [u8; 32] {
    Keccak256::digest(b).into()
}

impl DecodedTx {
    /// Whether the EVM ante handler takes this transaction.
    pub fn is_eth(&self) -> bool {
        matches!(&self.extension_options[..], [o] if o.type_url == ETHEREUM_OPTION)
    }

    /// The Ethereum message, which must be the only message.
    pub fn eth_msg(&self) -> Result<MsgEthereumTx> {
        let [msg] = &self.messages[..] else {
            let n = self.messages.len();
            return Err(internal(format!(
                "Ethereum transaction must have one message, got {n}"
            )));
        };
        if msg.type_url != MSG_ETHEREUM_TX {
            return Err(unknown_request(format!(
                "invalid message type {}",
                msg.type_url
            )));
        }
        MsgEthereumTx::decode(msg)
    }
}

/// Field numbers of the parts that differ between transaction types.
struct Layout {
    kind: EthTxKind,
    chain_id: Option<u32>,
    nonce: u32,
    tip_cap: u32,
    fee_cap: u32,
    gas: u32,
    /// `to`, `value` and `data` follow each other, as do `v`, `r` and `s`.
    to: u32,
    accesses: Option<u32>,
    v: u32,
}

const LEGACY: Layout = Layout {
    kind: EthTxKind::Legacy,
    chain_id: None,
    nonce: 1,
    tip_cap: 2,
    fee_cap: 2,
    gas: 3,
    to: 4,
    accesses: None,
    v: 7,
};
const ACCESS_LIST: Layout = Layout {
    kind: EthTxKind::AccessList,
    chain_id: Some(1),
    nonce: 2,
    tip_cap: 3,
    fee_cap: 3,
    gas: 4,
    to: 5,
    accesses: Some(8),
    v: 9,
};
const DYNAMIC_FEE: Layout = Layout {
    kind: EthTxKind::DynamicFee,
    chain_id: Some(1),
    nonce: 2,
    tip_cap: 3,
    fee_cap: 4,
    gas: 5,
    to: 6,
    accesses: Some(9),
    v: 10,
};

impl MsgEthereumTx {
    pub(crate) fn decode(msg: &AnyMsg) -> Result<Self> {
        let ty = schema().message(&MSG_ETHEREUM_TX[1..]);
        let m = Message::decode(ty, &msg.value, 0).map_err(tx_decode)?;
        let data = m
            .msg(1)
            .map(|any| any.packed(0))
            .transpose()
            .map_err(tx_decode)?;
        let size = f64::from_bits(m.num(2));
        Ok(Self {
            data,
            size,
            hash: m.text(3),
            from: m.text(4),
        })
    }

    fn data(&self) -> Result<(&Message, &'static Layout)> {
        let data = self
            .data
            .as_ref()
            .ok_or_else(|| internal("transaction data is not set"))?;
        let layout = match &*data.ty.name {
            "eth.evm.v1.LegacyTx" => &LEGACY,
            "eth.evm.v1.AccessListTx" => &ACCESS_LIST,
            _ => &DYNAMIC_FEE,
        };
        Ok((data, layout))
    }

    /// Reads the transaction without validating it. Go's handler recovers the
    /// sender from this form.
    pub fn tx(&self) -> Result<EthTx> {
        let (d, at) = self.data()?;
        let uint = |num| match parse_int(d.bytes(num)) {
            Some(i) if i.negative => Err(internal("integer cannot be negative")),
            i => Ok(i.unwrap_or_default().abs),
        };
        let trimmed = |num| {
            let b = d.bytes(num);
            b[b.iter().take_while(|x| **x == 0).count()..].to_vec()
        };
        let v = trimmed(at.v);
        let to = d.bytes(at.to);
        let mut tx = EthTx {
            kind: at.kind,
            chain_id: match at.chain_id {
                Some(num) => uint(num)?,
                None => protected_chain_id(&v).unwrap_or_default(),
            },
            nonce: d.num(at.nonce),
            gas_limit: d.num(at.gas),
            gas_fee_cap: uint(at.fee_cap)?,
            gas_tip_cap: uint(at.tip_cap)?,
            to: (!to.is_empty()).then(|| fit(&from_hex(to))),
            value: uint(at.to + 1)?,
            data: d.bytes(at.to + 2).to_vec(),
            access_list: at
                .accesses
                .map_or(vec![], |num| d.msgs(num).map(access).collect()),
            v,
            r: trimmed(at.v + 1),
            s: trimmed(at.v + 2),
            hash: [0; 32],
        };
        tx.hash = tx.canonical_hash();
        Ok(tx)
    }

    /// `MsgEthereumTx.Validate`. Go runs it with `GasKind::Default` on every
    /// Ethereum transaction before the ante handler.
    pub fn validate(&self, kind: GasKind) -> Result<EthTx> {
        let fail = |msg: &str| {
            Err(internal(format!("MsgEthereumTx ValidateError: {msg}")))
        };
        if !self.from.is_empty() && !is_hex_address(self.from.as_bytes()) {
            return fail("invalid from address");
        }
        if self.size != 0.0 {
            return fail("tx size is deprecated");
        }
        let (d, at) = self.data()?;
        let tx = self.tx()?;
        if tx.gas_limit == 0 || tx.gas_limit > i64::MAX as u64 {
            return fail("gas limit must be between 1 and math.MaxInt64");
        }
        let is_set = |num| parse_int(d.bytes(num)).is_some();
        match kind {
            GasKind::Default => {
                if !is_set(at.fee_cap) || !is_set(at.tip_cap) {
                    let present = |num| d.fields.contains_key(&num);
                    if at.kind == EthTxKind::DynamicFee
                        && present(at.fee_cap)
                        && present(at.tip_cap)
                    {
                        return Err(panicked("fee cap is empty"));
                    }
                    return fail("gas price cannot be nil");
                }
                if tx.gas_fee_cap < tx.gas_tip_cap {
                    return fail(
                        "max priority fee per gas higher than max fee per gas",
                    );
                }
                if tx
                    .gas_fee_cap
                    .checked_mul(U256::from(tx.gas_limit))
                    .is_none()
                {
                    return fail("gas fee out of bound");
                }
            }
            GasKind::ZeroGas if tx.to.is_none() => {
                return fail("zero-gas tx must not be contract creation");
            }
            GasKind::ZeroGas => {}
        }
        if tx.to.is_some() && !is_hex_address(d.bytes(at.to)) {
            return fail("invalid to address");
        }
        let has_chain_id = match at.chain_id {
            Some(num) => is_set(num),
            // `sender` rejects a v that is too long.
            None => {
                matches!(tx.v[..], [27 | 28])
                    || tx.v.len() > 32
                    || protected_chain_id(&tx.v).is_some()
            }
        };
        if !has_chain_id {
            return fail("chain ID must be set");
        }
        let hash: String = tx.hash.iter().map(|b| format!("{b:02x}")).collect();
        if self.hash.strip_prefix("0x") != Some(&hash) {
            return fail(&format!(
                "invalid tx hash {}, expected: 0x{hash}",
                self.hash
            ));
        }
        Ok(tx)
    }

    /// The signer according to the transaction's own chain ID.
    pub(crate) fn own_sender(&self) -> Result<EthAddress> {
        let tx = self.tx().map_err(|e| panicked(e.msg))?;
        tx.sender(tx.chain_id).map_err(|e| panicked(e.msg))
    }
}

/// The chain ID in an EIP-155 `v`, which is `chain_id * 2 + 35` plus 0 or 1.
fn protected_chain_id(v: &[u8]) -> Option<U256> {
    let v = U256::try_from_be_slice(v)?;
    Some(v.checked_sub(U256::from(35))? >> 1)
}

fn access(tuple: &Message) -> (EthAddress, Vec<[u8; 32]>) {
    let keys = tuple.list(2).iter().filter_map(|v| match v {
        Val::Bytes(b) => Some(fit(&from_hex(b))),
        _ => None,
    });
    (fit(&from_hex(tuple.bytes(1))), keys.collect())
}

/// A growing RLP list.
#[derive(Default)]
struct Rlp(Vec<u8>);

impl Rlp {
    fn header(out: &mut Vec<u8>, base: u8, len: usize) {
        if len < 56 {
            out.push(base + len as u8);
        } else {
            let be = len.to_be_bytes();
            let be = &be[be.iter().take_while(|b| **b == 0).count()..];
            out.push(base + 55 + be.len() as u8);
            out.extend(be);
        }
    }

    fn bytes(&mut self, b: &[u8]) -> &mut Self {
        if !matches!(b, [0..=0x7f]) {
            Self::header(&mut self.0, 0x80, b.len());
        }
        self.0.extend(b);
        self
    }

    fn uint(&mut self, v: U256) -> &mut Self {
        self.bytes(&v.to_be_bytes_trimmed_vec())
    }

    fn list(&mut self, items: &Rlp) -> &mut Self {
        Self::header(&mut self.0, 0xc0, items.0.len());
        self.0.extend(&items.0);
        self
    }
}

impl EthTx {
    /// The fields shared by the canonical encoding and the signed payload.
    fn payload(&self, chain_id: U256) -> Rlp {
        let mut out = Rlp::default();
        if self.kind != EthTxKind::Legacy {
            out.uint(chain_id);
        }
        out.uint(U256::from(self.nonce));
        if self.kind == EthTxKind::DynamicFee {
            out.uint(self.gas_tip_cap);
        }
        out.uint(self.gas_fee_cap).uint(U256::from(self.gas_limit));
        out.bytes(self.to.as_ref().map_or(&[], |a| &a[..]))
            .uint(self.value)
            .bytes(&self.data);
        if self.kind != EthTxKind::Legacy {
            let mut tuples = Rlp::default();
            for (address, keys) in &self.access_list {
                let mut slots = Rlp::default();
                for key in keys {
                    slots.bytes(key);
                }
                let mut tuple = Rlp::default();
                tuple.bytes(address).list(&slots);
                tuples.list(&tuple);
            }
            out.list(&tuples);
        }
        out
    }

    fn hash_of(&self, items: &Rlp) -> [u8; 32] {
        let mut out = Rlp::default();
        match self.kind {
            EthTxKind::Legacy => {}
            EthTxKind::AccessList => out.0.push(1),
            EthTxKind::DynamicFee => out.0.push(2),
        }
        keccak(&out.list(items).0)
    }

    fn canonical_hash(&self) -> [u8; 32] {
        let mut items = self.payload(self.chain_id);
        items.bytes(&self.v).bytes(&self.r).bytes(&self.s);
        self.hash_of(&items)
    }

    /// Recovers the sender. A protected transaction must name `chain_id`, and a
    /// legacy one signed without a chain ID is accepted, as in Go.
    pub fn sender(&self, chain_id: U256) -> Result<EthAddress> {
        let fail = |msg: &str| {
            let msg = format!("couldn't retrieve sender address from the ethereum transaction: {msg}");
            invalid_signer(msg)
        };
        let mut signed = self.payload(chain_id);
        let odd = match (self.kind, &self.v[..]) {
            (EthTxKind::Legacy, [v @ (27 | 28)]) => *v == 28,
            (EthTxKind::Legacy, v) => {
                if protected_chain_id(v) != Some(chain_id) {
                    return Err(fail("invalid chain id for signer"));
                }
                signed.uint(chain_id).bytes(&[]).bytes(&[]);
                v[v.len() - 1] % 2 == 0
            }
            _ if self.chain_id != chain_id => {
                return Err(fail("invalid chain id for signer"))
            }
            (_, []) => false,
            (_, [1]) => true,
            _ => return Err(fail("invalid transaction v, r, s values")),
        };
        self.recover(&self.hash_of(&signed), odd)
            .ok_or_else(|| fail("invalid transaction v, r, s values"))
    }

    fn recover(&self, hash: &[u8; 32], odd: bool) -> Option<EthAddress> {
        if self.r.len() > 32 || self.s.len() > 32 {
            return None;
        }
        let (r, s) = (fit::<32>(&self.r), fit::<32>(&self.s));
        // Checks 0 < r, s < n.
        let signature = EcdsaSignature::from_scalars(r, s).ok()?;
        if signature.normalize_s().is_some() {
            return None; // s is in the upper half
        }
        let id = RecoveryId::new(odd, false);
        let key =
            VerifyingKey::recover_from_prehash(hash, &signature, id).ok()?;
        Some(fit(&keccak(&key.to_encoded_point(false).as_bytes()[1..])))
    }
}
