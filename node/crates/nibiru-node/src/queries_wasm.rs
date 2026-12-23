//! Lists of Wasm codes and contract records, as in x/wasm/keeper/querier.go.

use nibiru_node_fees::sdk;
use nibiru_node_types::KvRead;
use nibiru_node_wasm_host::{
    encode_address, keys,
    proto::{AccessConfig, CodeInfo},
    wasm, WasmHost,
};
use nibiru_std::proto::cosmos::base::query::v1beta1::PageResponse;
use prost::Message;

use crate::messages::parse_address;
use crate::queries::{
    from_proto, paginate, request, status, ListRequest, PageRequest,
};
use crate::{Error, Result};

const MAX_PAGE: u64 = 100;

#[derive(Clone, PartialEq, prost::Message)]
struct AllStateRequest {
    #[prost(string, tag = "1")]
    address: String,
    #[prost(message, optional, tag = "2")]
    pagination: Option<PageRequest>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct AllStateResponse {
    #[prost(message, repeated, tag = "1")]
    models: Vec<Model>,
    #[prost(message, optional, tag = "2")]
    pagination: Option<PageResponse>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct Model {
    #[prost(bytes = "vec", tag = "1")]
    key: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    value: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct CodesResponse {
    #[prost(message, repeated, tag = "1")]
    code_infos: Vec<Code>,
    #[prost(message, optional, tag = "2")]
    pagination: Option<PageResponse>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct Code {
    #[prost(uint64, tag = "1")]
    code_id: u64,
    #[prost(string, tag = "2")]
    creator: String,
    #[prost(bytes = "vec", tag = "3")]
    data_hash: Vec<u8>,
    #[prost(message, optional, tag = "6")]
    instantiate_permission: Option<AccessConfig>,
}

impl Code {
    fn new(code_id: u64, info: CodeInfo) -> Self {
        Self {
            code_id,
            creator: info.creator,
            data_hash: info.code_hash,
            instantiate_permission: Some(info.instantiate_config),
        }
    }
}

#[derive(Clone, PartialEq, prost::Message)]
struct CodeRequest {
    #[prost(uint64, tag = "1")]
    code_id: u64,
}

#[derive(Clone, PartialEq, prost::Message)]
struct CodeResponse {
    #[prost(message, optional, tag = "1")]
    code_info: Option<Code>,
    #[prost(bytes = "vec", tag = "2")]
    data: Vec<u8>,
}

/// These lists can be long, so Go serves them only by key and in short pages.
fn short_page(page: Option<PageRequest>) -> Result<Option<PageRequest>> {
    let mut page = page.unwrap_or_default();
    if page.offset != 0 || page.count_total {
        return Err(status(
            "InvalidArgument",
            "offset and count queries not supported",
        ));
    }
    if page.limit == 0 || page.limit > MAX_PAGE {
        page.limit = MAX_PAGE;
    }
    Ok(Some(page))
}

pub(crate) fn all_contract_state(
    view: &dyn KvRead,
    path: &str,
    data: &[u8],
) -> Result<Vec<u8>> {
    let request: AllStateRequest = request(path, data)?;
    let contract =
        parse_address(&request.address, "nibi").map_err(sdk::invalid_request)?;
    let page = short_page(request.pagination)?;
    if view.get(&keys::contract(&contract))?.is_none() {
        let address = encode_address(&contract);
        let error = wasm::NO_SUCH_CONTRACT.wrap(format!("address {address}"));
        return Err(error.into());
    }
    let store = keys::contract_store(&contract);
    let (models, pagination) = paginate(view, &store, page, |key, value| {
        Ok(Some(Model {
            key: key.to_vec(),
            value: value.to_vec(),
        }))
    })?;
    Ok(AllStateResponse { models, pagination }.encode_to_vec())
}

/// A code with its Wasm bytes.
pub(crate) fn code(
    view: &dyn KvRead,
    host: &WasmHost,
    path: &str,
    data: &[u8],
) -> Result<Vec<u8>> {
    let CodeRequest { code_id } = request(path, data)?;
    if code_id == 0 {
        return Err(wasm::INVALID.wrap("code id").into());
    }
    let Some(record) = view.get(&keys::code(code_id))? else {
        let text = format!("code id {code_id}");
        return Err(wasm::NO_SUCH_CODE.wrap(text).into());
    };
    let info: CodeInfo = from_proto(&record)?;
    let data = host.code(&info.code_hash)?;
    let code_info = Some(Code::new(code_id, info));
    Ok(CodeResponse { code_info, data }.encode_to_vec())
}

pub(crate) fn codes(
    view: &dyn KvRead,
    path: &str,
    data: &[u8],
) -> Result<Vec<u8>> {
    let ListRequest { pagination } = request(path, data)?;
    let page = short_page(pagination)?;
    let mut prefix = keys::code(0);
    prefix.truncate(prefix.len() - size_of::<u64>());
    let (code_infos, pagination) =
        paginate(view, &prefix, page, |key, value| {
            let id = key
                .try_into()
                .map_err(|_| Error::Node("corrupt code id".into()))?;
            Ok(Some(Code::new(u64::from_be_bytes(id), from_proto(value)?)))
        })?;
    Ok(CodesResponse {
        code_infos,
        pagination,
    }
    .encode_to_vec())
}
