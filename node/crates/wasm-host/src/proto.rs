//! Protobuf types of `cosmwasm.wasm.v1`: records in the `wasm` store and
//! the module's messages. Field order and presence match the Go encoding.

use prost::Message;

/// `cosmos.base.v1beta1.Coin`, whose denom Go does not check for UTF-8.
#[derive(Clone, PartialEq, Message)]
pub struct Coin {
    #[prost(bytes = "vec", tag = "1")]
    pub denom: Vec<u8>,
    #[prost(string, tag = "2")]
    pub amount: String,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, prost::Enumeration)]
#[repr(i32)]
pub enum AccessType {
    Unspecified = 0,
    Nobody = 1,
    Everybody = 3,
    AnyOfAddresses = 4,
}

#[derive(Clone, PartialEq, Message)]
pub struct AccessConfig {
    #[prost(enumeration = "AccessType", tag = "1")]
    pub permission: i32,
    #[prost(bytes = "vec", repeated, tag = "3")]
    pub addresses: Vec<Vec<u8>>,
}

#[derive(Clone, PartialEq, Message)]
pub struct Params {
    #[prost(message, required, tag = "1")]
    pub code_upload_access: AccessConfig,
    #[prost(enumeration = "AccessType", tag = "2")]
    pub instantiate_default_permission: i32,
}

#[derive(Clone, PartialEq, Message)]
pub struct CodeInfo {
    #[prost(bytes = "vec", tag = "1")]
    pub code_hash: Vec<u8>,
    #[prost(string, tag = "2")]
    pub creator: String,
    #[prost(message, required, tag = "5")]
    pub instantiate_config: AccessConfig,
}

#[derive(Clone, PartialEq, Message)]
pub struct AbsoluteTxPosition {
    #[prost(uint64, tag = "1")]
    pub block_height: u64,
    /// Block gas used when the record was made, despite its name.
    #[prost(uint64, tag = "2")]
    pub tx_index: u64,
}

#[derive(Clone, PartialEq, Message)]
pub struct ContractInfo {
    #[prost(uint64, tag = "1")]
    pub code_id: u64,
    #[prost(string, tag = "2")]
    pub creator: String,
    #[prost(string, tag = "3")]
    pub admin: String,
    #[prost(string, tag = "4")]
    pub label: String,
    #[prost(message, optional, tag = "5")]
    pub created: Option<AbsoluteTxPosition>,
    #[prost(string, tag = "6")]
    pub ibc_port_id: String,
    #[prost(message, optional, tag = "7")]
    pub extension: Option<prost_types::Any>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, prost::Enumeration)]
#[repr(i32)]
pub enum HistoryOperation {
    Unspecified = 0,
    Init = 1,
    Migrate = 2,
    Genesis = 3,
}

#[derive(Clone, PartialEq, Message)]
pub struct ContractCodeHistoryEntry {
    #[prost(enumeration = "HistoryOperation", tag = "1")]
    pub operation: i32,
    #[prost(uint64, tag = "2")]
    pub code_id: u64,
    #[prost(message, optional, tag = "3")]
    pub updated: Option<AbsoluteTxPosition>,
    #[prost(bytes = "vec", tag = "4")]
    pub msg: Vec<u8>,
}

// Messages. An empty response encodes to no bytes and has no type here. Text is
// bytes, because Go accepts invalid UTF-8 here and refuses it in later checks.

#[derive(Clone, PartialEq, Message)]
pub struct MsgStoreCode {
    #[prost(bytes = "vec", tag = "1")]
    pub sender: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub wasm_byte_code: Vec<u8>,
    #[prost(message, optional, tag = "5")]
    pub instantiate_permission: Option<AccessConfig>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgStoreCodeResponse {
    #[prost(uint64, tag = "1")]
    pub code_id: u64,
    #[prost(bytes = "vec", tag = "2")]
    pub checksum: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgInstantiateContract {
    #[prost(bytes = "vec", tag = "1")]
    pub sender: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub admin: Vec<u8>,
    #[prost(uint64, tag = "3")]
    pub code_id: u64,
    #[prost(bytes = "vec", tag = "4")]
    pub label: Vec<u8>,
    #[prost(bytes = "vec", tag = "5")]
    pub msg: Vec<u8>,
    #[prost(message, repeated, tag = "6")]
    pub funds: Vec<Coin>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgInstantiateContractResponse {
    #[prost(string, tag = "1")]
    pub address: String,
    #[prost(bytes = "vec", tag = "2")]
    pub data: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgInstantiateContract2 {
    #[prost(bytes = "vec", tag = "1")]
    pub sender: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub admin: Vec<u8>,
    #[prost(uint64, tag = "3")]
    pub code_id: u64,
    #[prost(bytes = "vec", tag = "4")]
    pub label: Vec<u8>,
    #[prost(bytes = "vec", tag = "5")]
    pub msg: Vec<u8>,
    #[prost(message, repeated, tag = "6")]
    pub funds: Vec<Coin>,
    #[prost(bytes = "vec", tag = "7")]
    pub salt: Vec<u8>,
    #[prost(bool, tag = "8")]
    pub fix_msg: bool,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgInstantiateContract2Response {
    #[prost(string, tag = "1")]
    pub address: String,
    #[prost(bytes = "vec", tag = "2")]
    pub data: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgExecuteContract {
    #[prost(bytes = "vec", tag = "1")]
    pub sender: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub contract: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    pub msg: Vec<u8>,
    #[prost(message, repeated, tag = "5")]
    pub funds: Vec<Coin>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgExecuteContractResponse {
    #[prost(bytes = "vec", tag = "1")]
    pub data: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgMigrateContract {
    #[prost(bytes = "vec", tag = "1")]
    pub sender: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub contract: Vec<u8>,
    #[prost(uint64, tag = "3")]
    pub code_id: u64,
    #[prost(bytes = "vec", tag = "4")]
    pub msg: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgMigrateContractResponse {
    #[prost(bytes = "vec", tag = "1")]
    pub data: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgUpdateAdmin {
    #[prost(bytes = "vec", tag = "1")]
    pub sender: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub new_admin: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    pub contract: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgClearAdmin {
    #[prost(bytes = "vec", tag = "1")]
    pub sender: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    pub contract: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgUpdateInstantiateConfig {
    #[prost(bytes = "vec", tag = "1")]
    pub sender: Vec<u8>,
    #[prost(uint64, tag = "2")]
    pub code_id: u64,
    #[prost(message, optional, tag = "3")]
    pub new_instantiate_permission: Option<AccessConfig>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgUpdateParams {
    #[prost(bytes = "vec", tag = "1")]
    pub authority: Vec<u8>,
    #[prost(message, required, tag = "2")]
    pub params: Params,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgSudoContract {
    #[prost(bytes = "vec", tag = "1")]
    pub authority: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub contract: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    pub msg: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgSudoContractResponse {
    #[prost(bytes = "vec", tag = "1")]
    pub data: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgPinCodes {
    #[prost(bytes = "vec", tag = "1")]
    pub authority: Vec<u8>,
    #[prost(uint64, repeated, tag = "2")]
    pub code_ids: Vec<u64>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgUnpinCodes {
    #[prost(bytes = "vec", tag = "1")]
    pub authority: Vec<u8>,
    #[prost(uint64, repeated, tag = "2")]
    pub code_ids: Vec<u64>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgStoreAndInstantiateContract {
    #[prost(bytes = "vec", tag = "1")]
    pub authority: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    pub wasm_byte_code: Vec<u8>,
    #[prost(message, optional, tag = "4")]
    pub instantiate_permission: Option<AccessConfig>,
    #[prost(bool, tag = "5")]
    pub unpin_code: bool,
    #[prost(bytes = "vec", tag = "6")]
    pub admin: Vec<u8>,
    #[prost(bytes = "vec", tag = "7")]
    pub label: Vec<u8>,
    #[prost(bytes = "vec", tag = "8")]
    pub msg: Vec<u8>,
    #[prost(message, repeated, tag = "9")]
    pub funds: Vec<Coin>,
    #[prost(bytes = "vec", tag = "10")]
    pub source: Vec<u8>,
    #[prost(bytes = "vec", tag = "11")]
    pub builder: Vec<u8>,
    /// Go tells an empty hash from an absent one.
    #[prost(bytes = "vec", optional, tag = "12")]
    pub code_hash: Option<Vec<u8>>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgStoreAndInstantiateContractResponse {
    #[prost(string, tag = "1")]
    pub address: String,
    #[prost(bytes = "vec", tag = "2")]
    pub data: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgAddCodeUploadParamsAddresses {
    #[prost(bytes = "vec", tag = "1")]
    pub authority: Vec<u8>,
    #[prost(bytes = "vec", repeated, tag = "2")]
    pub addresses: Vec<Vec<u8>>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgRemoveCodeUploadParamsAddresses {
    #[prost(bytes = "vec", tag = "1")]
    pub authority: Vec<u8>,
    #[prost(bytes = "vec", repeated, tag = "2")]
    pub addresses: Vec<Vec<u8>>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgStoreAndMigrateContract {
    #[prost(bytes = "vec", tag = "1")]
    pub authority: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub wasm_byte_code: Vec<u8>,
    #[prost(message, optional, tag = "3")]
    pub instantiate_permission: Option<AccessConfig>,
    #[prost(bytes = "vec", tag = "4")]
    pub contract: Vec<u8>,
    #[prost(bytes = "vec", tag = "5")]
    pub msg: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgStoreAndMigrateContractResponse {
    #[prost(uint64, tag = "1")]
    pub code_id: u64,
    #[prost(bytes = "vec", tag = "2")]
    pub checksum: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    pub data: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgUpdateContractLabel {
    #[prost(bytes = "vec", tag = "1")]
    pub sender: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    pub new_label: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    pub contract: Vec<u8>,
}

// Messages of `cosmos.distribution.v1beta1`, which nibiru-std does not export.

#[derive(Clone, PartialEq, Message)]
pub struct MsgSetWithdrawAddress {
    #[prost(string, tag = "1")]
    pub delegator_address: String,
    #[prost(string, tag = "2")]
    pub withdraw_address: String,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgWithdrawDelegatorReward {
    #[prost(string, tag = "1")]
    pub delegator_address: String,
    #[prost(string, tag = "2")]
    pub validator_address: String,
}

#[derive(Clone, PartialEq, Message)]
pub struct MsgFundCommunityPool {
    #[prost(message, repeated, tag = "1")]
    pub amount: Vec<Coin>,
    #[prost(string, tag = "2")]
    pub depositor: String,
}
