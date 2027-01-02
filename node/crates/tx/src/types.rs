//! Decoded transaction types. Addresses are raw bytes. Text that Go accepts
//! without checking UTF-8 stays as bytes when it reaches sign bytes or a
//! length check (`memo`).

use nibiru_node_types::AnyMsg;
pub use ruint::aliases::U256;

/// `cosmossdk.io/math.Int` as decoded: 256 bits plus a sign.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Int {
    pub negative: bool,
    pub abs: U256,
}

/// `amount` is `None` when the encoded amount was empty (a nil Go `Int`).
/// `DecodedTx::validate_basic` rejects nil and negative fee amounts.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Coin {
    pub denom: String,
    pub amount: Option<Int>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Fee {
    pub amount: Vec<Coin>,
    pub gas_limit: u64,
    /// Bech32, empty when unset.
    pub payer: String,
    /// Bech32, empty when unset.
    pub granter: String,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Tip {
    pub amount: Vec<Coin>,
    pub tipper: String,
}

/// A public key as carried by a transaction. Key lengths are not checked here,
/// because Go accepts any length when it decodes.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum PubKey {
    Secp256k1(Vec<u8>),
    Secp256r1(Vec<u8>),
    Ed25519(Vec<u8>),
    EthSecp256k1(Vec<u8>),
    Multisig {
        threshold: u32,
        keys: Vec<PubKey>,
        /// `keys` as they were sent. Go stores and signs over these bytes,
        /// and only encodes the outer key again.
        sent: Vec<AnyMsg>,
    },
    /// A registered type that cannot sign, such as a module credential.
    Other(AnyMsg),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SignMode {
    Direct,
    DirectAux,
    LegacyAminoJson,
    /// Any other enum number. Go decodes it and then refuses to sign over it.
    Other(i32),
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ModeInfo {
    Single(SignMode),
    Multi {
        bit_array: BitArray,
        modes: Vec<ModeInfo>,
    },
    /// The message was present and empty.
    Unset,
}

/// `cosmos.crypto.multisig.v1beta1.CompactBitArray`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct BitArray {
    pub extra_bits_stored: u32,
    pub elems: Vec<u8>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SignerInfo {
    pub public_key: Option<PubKey>,
    /// `None` when the field is absent, which Go allows for simulation.
    pub mode_info: Option<ModeInfo>,
    pub sequence: u64,
}

/// A signature paired with its mode. For multisig, `Multi` holds one entry
/// per participating key, in the order of the set bits.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum SignatureData {
    Single {
        mode: SignMode,
        signature: Vec<u8>,
    },
    Multi {
        bit_array: BitArray,
        signatures: Vec<SignatureData>,
    },
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Signature {
    pub public_key: Option<PubKey>,
    pub data: Option<SignatureData>,
    pub sequence: u64,
}

/// A transaction that passed `decode`: every byte is accounted for by a known
/// type, and every `Any` resolved. Stateless checks beyond that are separate,
/// as in Go: `validate_basic`, `signers`, `sign_bytes`.
#[derive(Clone, Debug)]
pub struct DecodedTx {
    /// Exact bytes from the wire. `SIGN_MODE_DIRECT` signs over these.
    pub body_bytes: Vec<u8>,
    pub auth_info_bytes: Vec<u8>,
    pub signatures: Vec<Vec<u8>>,

    pub messages: Vec<AnyMsg>,
    pub memo: Vec<u8>,
    pub timeout_height: u64,
    pub extension_options: Vec<AnyMsg>,
    pub non_critical_extension_options: Vec<AnyMsg>,
    /// The body had unknown fields numbered with bit 11 set. Amino JSON
    /// signing refuses such a transaction.
    pub has_unknown_non_criticals: bool,

    pub signer_infos: Vec<SignerInfo>,
    /// `None` fails `validate_basic`.
    pub fee: Option<Fee>,
    pub tip: Option<Tip>,
}

/// What a signer signs over besides the transaction itself.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct SignerData {
    /// Bech32 address of the signer.
    pub address: String,
    pub chain_id: String,
    pub account_number: u64,
    pub sequence: u64,
    /// The account's key. Only `SignMode::DirectAux` signs over it.
    pub public_key: Option<PubKey>,
}

/// An Ethereum transaction as wrapped in a Cosmos message.
#[derive(Clone, Debug)]
pub struct MsgEthereumTx {
    pub(crate) data: Option<crate::message::Message>,
    pub(crate) size: f64,
    /// The hash the sender claims. `validate` compares it with the real one.
    pub hash: String,
    /// Hex sender address, unchecked. Use `EthTx::sender` instead.
    pub from: String,
}

pub type EthAddress = [u8; 20];

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum EthTxKind {
    Legacy,
    AccessList,
    DynamicFee,
}

/// Which fee checks `MsgEthereumTx::validate` runs. `ZeroGas` is for calls to
/// contracts in the sudo module's always-zero-gas list.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum GasKind {
    Default,
    ZeroGas,
}

/// An Ethereum transaction. Prices are wei per unit of gas. Absent integers
/// are zero; `MsgEthereumTx::validate` rejects the ones Go requires.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct EthTx {
    pub kind: EthTxKind,
    /// Zero for a legacy transaction signed without EIP-155 protection.
    pub chain_id: U256,
    pub nonce: u64,
    pub gas_limit: u64,
    /// Gas price, or the fee cap for `DynamicFee`.
    pub gas_fee_cap: U256,
    /// Gas price, or the tip cap for `DynamicFee`.
    pub gas_tip_cap: U256,
    /// `None` creates a contract.
    pub to: Option<EthAddress>,
    pub value: U256,
    pub data: Vec<u8>,
    pub access_list: Vec<(EthAddress, Vec<[u8; 32]>)>,
    /// Signature integers, big-endian without leading zeros. Go does not bound
    /// them when it decodes; `sender` rejects values that are out of range.
    pub v: Vec<u8>,
    pub r: Vec<u8>,
    pub s: Vec<u8>,
    /// Keccak-256 of the canonical encoding.
    pub hash: [u8; 32],
}
