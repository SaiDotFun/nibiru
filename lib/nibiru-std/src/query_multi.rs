use cosmwasm_std::{
    to_json_vec, Binary, CustomQuery, Empty, QuerierWrapper, QueryRequest,
    StdError, StdResult,
};
use prost::Message;

#[derive(serde::Serialize)]
struct MultiQuery {
    query_multi: Binary,
}

#[derive(Message)]
struct BatchRequest {
    #[prost(message, repeated, tag = "1")]
    queries: Vec<Query>,
}

#[derive(Message)]
struct Query {
    #[prost(string, tag = "1")]
    path: String,
    #[prost(bytes, tag = "2")]
    data: Vec<u8>,
}

#[derive(Message)]
struct BatchResponse {
    #[prost(message, repeated, tag = "1")]
    results: Vec<Item>,
}

#[derive(Message)]
struct Item {
    #[prost(oneof = "MultiQueryResult", tags = "1, 2")]
    result: Option<MultiQueryResult>,
}

/// One Stargate result. An empty protobuf message is a successful data item.
#[derive(Clone, PartialEq, prost::Oneof)]
pub enum MultiQueryResult {
    #[prost(bytes, tag = "1")]
    Data(Vec<u8>),
    #[prost(string, tag = "2")]
    Error(String),
}

impl MultiQueryResult {
    /// Decode this slot using the response type for the corresponding request.
    pub fn decode<T: Message + Default>(&self) -> StdResult<T> {
        match self {
            Self::Data(bytes) => T::decode(bytes.as_slice()).map_err(|err| {
                StdError::parse_err(std::any::type_name::<T>(), err.to_string())
            }),
            Self::Error(err) => Err(StdError::generic_err(err)),
        }
    }
}

/// Run allowlisted Stargate queries in one host call, preserving input order.
/// Build each request with `NibiruStargateQuery::into_stargate_query`.
/// Individual failures occupy their original slots. Invalid batches and
/// transport failures return an outer error. A batch can contain up to
/// 256 queries. The serialized JSON request must fit in 64 KiB including
/// base64 encoding. The host limits the protobuf response to 1 MiB.
///
/// ```rust
/// use cosmwasm_std::Deps;
/// use nibiru_std::{query_multi, proto::{cosmos::bank::v1beta1::*, NibiruStargateQuery}};
///
/// fn read(deps: Deps, address: String, denom: String) -> anyhow::Result<()> {
///     let balance = QueryBalanceRequest { address, denom: denom.clone() };
///     let supply = QuerySupplyOfRequest { denom };
///     let results = query_multi(&deps.querier, vec![
///         balance.into_stargate_query()?,
///         supply.into_stargate_query()?,
///     ])?;
///     let balance: QueryBalanceResponse = results[0].decode()?;
///     let supply: QuerySupplyOfResponse = results[1].decode()?;
///     Ok(())
/// }
/// ```
pub fn query_multi<C: CustomQuery>(
    querier: &QuerierWrapper<C>,
    requests: Vec<QueryRequest<Empty>>,
) -> StdResult<Vec<MultiQueryResult>> {
    let count = requests.len();
    if count > 256 {
        return Err(StdError::generic_err("query_multi exceeds 256 queries"));
    }
    let mut queries = Vec::with_capacity(count);
    for request in requests {
        let QueryRequest::Stargate { path, data } = request else {
            return Err(StdError::generic_err(
                "query_multi requires Stargate queries",
            ));
        };
        queries.push(Query {
            path,
            data: data.into(),
        });
    }

    let request = QueryRequest::Custom(MultiQuery {
        query_multi: BatchRequest { queries }.encode_to_vec().into(),
    });
    let encoded = to_json_vec(&request)?;
    if encoded.len() > 64 * 1024 {
        return Err(StdError::generic_err("query_multi request exceeds 64 KiB"));
    }
    let response = querier
        .raw_query(&encoded)
        .into_result()
        .map_err(|err| StdError::generic_err(err.to_string()))?
        .into_result()
        .map_err(StdError::generic_err)?;
    let batch = BatchResponse::decode(response.as_slice())
        .map_err(|err| StdError::parse_err("BatchResponse", err.to_string()))?;
    if batch.results.len() != count {
        return Err(StdError::generic_err("query_multi result count mismatch"));
    }
    batch
        .results
        .into_iter()
        .map(|item| {
            item.result.ok_or_else(|| {
                StdError::generic_err("missing query_multi result")
            })
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::proto::{cosmos::bank::v1beta1::*, NibiruStargateQuery};
    use cosmwasm_std::{ContractResult, Querier, QuerierResult, SystemResult};

    struct Host(&'static [u8]);

    impl Querier for Host {
        fn raw_query(&self, request: &[u8]) -> QuerierResult {
            let wire: serde_json::Value =
                serde_json::from_slice(request).unwrap();
            let encoded = wire["custom"]["query_multi"].as_str().unwrap();
            let bytes = Binary::from_base64(encoded).unwrap();
            let batch = BatchRequest::decode(bytes.as_slice()).unwrap();
            assert_eq!(batch.queries.len(), 3);
            assert_eq!(
                batch.queries[0].path,
                "/cosmos.bank.v1beta1.Query/Balance"
            );
            assert_eq!(
                batch.queries[2].path,
                "/cosmos.bank.v1beta1.Query/SupplyOf"
            );
            assert_eq!(batch.queries[2].data, b"\x0a\x05unibi");
            SystemResult::Ok(ContractResult::Ok(self.0.into()))
        }
    }

    fn batch(response: &'static [u8]) -> StdResult<Vec<MultiQueryResult>> {
        let balance = QueryBalanceRequest::default()
            .into_stargate_query()
            .unwrap();
        let supply = QuerySupplyOfRequest {
            denom: "unibi".into(),
        }
        .into_stargate_query()
        .unwrap();
        query_multi(
            &QuerierWrapper::<Empty>::new(&Host(response)),
            vec![balance.clone(), balance, supply],
        )
    }

    #[test]
    fn query_multi_decodes_empty_success_error_and_typed_result() {
        // Three wire entries: empty bytes, error "bad", supply amount "7".
        let results = batch(b"\x0a\x02\x0a\x00\x0a\x05\x12\x03bad\x0a\x07\x0a\x05\x0a\x03\x12\x01\x37").unwrap();
        assert_eq!(
            results[0].decode::<QueryBalanceResponse>().unwrap(),
            QueryBalanceResponse::default()
        );
        assert_eq!(
            results[1].decode::<QueryBalanceResponse>().unwrap_err(),
            StdError::generic_err("bad")
        );
        assert_eq!(
            results[2]
                .decode::<QuerySupplyOfResponse>()
                .unwrap()
                .amount
                .unwrap()
                .amount,
            "7"
        );
    }

    #[test]
    fn query_multi_rejects_missing_and_malformed_results() {
        assert!(batch(b"").is_err());
        assert!(batch(b"\x0a\x00\x0a\x00\x0a\x00").is_err());
        assert!(batch(b"\xff").is_err());
    }

    #[test]
    fn query_multi_checks_limits_before_calling_host() {
        struct NoHost;
        impl Querier for NoHost {
            fn raw_query(&self, _: &[u8]) -> QuerierResult {
                panic!("oversized request reached the host")
            }
        }
        let querier = QuerierWrapper::<Empty>::new(&NoHost);
        let request = |size| QueryRequest::Stargate {
            path: "/cosmos.bank.v1beta1.Query/Balance".into(),
            data: vec![0; size].into(),
        };
        assert!(query_multi(&querier, vec![request(1); 257]).is_err());
        // The payload fits before base64 encoding.
        assert!(query_multi(&querier, vec![request(49_152)]).is_err());
    }

    #[test]
    fn query_multi_rejects_non_stargate_before_calling_host() {
        let querier = Host(b"");
        assert!(query_multi(
            &QuerierWrapper::<Empty>::new(&querier),
            vec![QueryRequest::Custom(Empty {})]
        )
        .is_err());
    }
}
