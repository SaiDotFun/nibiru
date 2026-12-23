//! Reads of committed state, beside block execution.

use std::panic::{catch_unwind, AssertUnwindSafe};
use std::sync::Arc;

use nibiru_node_abci::abci::{RequestQuery, ResponseQuery};
use nibiru_node_ante::Mode;
use nibiru_node_fees::{sdk, AuthModule, BankModule, TxGas};
use nibiru_node_store::{apply, Overlay, View};
use nibiru_node_types::{BlockCtx, GasMeter, KvRead};
use nibiru_node_wasm_host::{
    decode_address, encode_address, keys, proto::ContractInfo,
    validate_contract_json, wasm, Ctx, State,
};
use nibiru_std::proto::cosmos::base::abci::v1beta1::{
    GasInfo, Result as SimulateResult, TxMsgData,
};
use nibiru_std::proto::cosmos::tx::v1beta1::{
    SimulateRequest, SimulateResponse,
};
use nibiru_std::proto::tendermint::abci as std_abci;
use prost::Message;

use crate::app::lock;
use crate::queries::{self, status};
use crate::{Error, NodeApp, Result, TxResult};

/// Gas limit of a contract query from outside the chain.
const QUERY_GAS: u64 = 3_000_000;

/// The state after one block, unaffected by later blocks.
#[derive(Clone)]
pub struct QueryState {
    /// The block that produced this state.
    pub ctx: BlockCtx,
    pub view: Arc<View>,
}

/// Contract queries, `proto/cosmwasm/wasm/v1/query.proto`.
mod wire {
    use super::ContractInfo;

    /// Contract info, or with `data` a raw or smart query.
    #[derive(Clone, PartialEq, prost::Message)]
    pub struct ContractRequest {
        #[prost(string, tag = "1")]
        pub address: String,
        #[prost(bytes = "vec", tag = "2")]
        pub data: Vec<u8>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct DataResponse {
        #[prost(bytes = "vec", tag = "1")]
        pub data: Vec<u8>,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct ContractInfoResponse {
        #[prost(string, tag = "1")]
        pub address: String,
        #[prost(message, optional, tag = "2")]
        pub contract_info: Option<ContractInfo>,
    }
}

impl NodeApp {
    /// The state after `height`, or the latest. Fails if it is pruned or ahead.
    pub fn state_at(&self, height: Option<u64>) -> Result<QueryState> {
        Ok(QueryState::open(self.store(), height)?)
    }

    /// Runs a transaction on the mempool's state and keeps nothing.
    /// Signatures may be missing.
    pub fn simulate(&self, tx: &[u8]) -> Result<TxResult> {
        let (mut env, view, pending) = {
            let check = lock(&self.check)?;
            // The view under `pending`: a commit may have moved the store on.
            (
                check.env.clone(),
                check.view.clone(),
                check.state.writes().clone(),
            )
        };
        let mut state = Overlay::new(view);
        apply(pending, &mut state)?;
        Ok(self
            .modules
            .run_tx(&mut env, &mut state, Mode::Simulate, tx)?)
    }

    /// Answers a gRPC method by its full path with the encoded response.
    pub fn grpc(
        &self,
        state: &QueryState,
        path: &str,
        data: &[u8],
    ) -> Result<Vec<u8>> {
        let view: &dyn KvRead = &*state.view;
        if let Some(answer) = queries::answer(view, path, data)? {
            return Ok(answer);
        }
        if let Some(method) = path.strip_prefix("/eth.evm.v1.Query/") {
            return crate::evm_query::answer(
                &self.modules.wasm,
                state,
                method,
                data,
            );
        }
        match path {
            "/cosmos.bank.v1beta1.Query/Balance"
            | "/cosmos.bank.v1beta1.Query/AllBalances"
            | "/cosmos.bank.v1beta1.Query/SpendableBalances"
            | "/cosmos.bank.v1beta1.Query/TotalSupply"
            | "/cosmos.bank.v1beta1.Query/SupplyOf" => {
                queries::check_account_request(path, data)?;
                Ok(BankModule::answer(view, path, data)?)
            }
            "/cosmos.auth.v1beta1.Query/Account" => {
                queries::check_account_request(path, data)?;
                Ok(AuthModule::answer(view, path, data)?)
            }
            "/cosmwasm.wasm.v1.Query/ContractInfo"
            | "/cosmwasm.wasm.v1.Query/RawContractState"
            | "/cosmwasm.wasm.v1.Query/SmartContractState" => {
                let method = path.rsplit('/').next().unwrap_or_default();
                self.contract_query(state, method, data)
            }
            "/cosmwasm.wasm.v1.Query/Code" => {
                crate::queries_wasm::code(view, &self.modules.wasm, path, data)
            }
            "/cosmos.tx.v1beta1.Service/Simulate" => self.simulate_request(data),
            // Before the request is read, and without the path, as in Go.
            _ => Err(sdk::unknown_request("unknown query path").into()),
        }
    }

    #[allow(deprecated)] // Clients still use the old fields.
    fn simulate_request(&self, data: &[u8]) -> Result<Vec<u8>> {
        let SimulateRequest { tx, tx_bytes } =
            SimulateRequest::decode(data).map_err(sdk::invalid_request)?;
        // Older clients send the decoded transaction.
        let tx_bytes = match tx {
            Some(tx) if tx_bytes.is_empty() => tx.encode_to_vec(),
            _ => tx_bytes.to_vec(),
        };
        if tx_bytes.is_empty() {
            return Err(status(
                "InvalidArgument",
                "empty txBytes is not allowed",
            ));
        }
        let r = self.simulate(&tx_bytes)?;
        if r.code != 0 {
            return Err(status(
                "Unknown",
                format!(
                    "{} With gas wanted: '{}' and gas used: '{}' ",
                    r.log, r.gas_wanted, r.gas_used
                ),
            ));
        }
        let responses = TxMsgData::decode(&r.data[..])
            .map_err(|e| Error::Node(format!("simulated response: {e}")))?;
        let attribute = |(key, value)| std_abci::EventAttribute {
            key,
            value,
            index: false, // As in Go: only blocks mark events for the index.
        };
        let events = r
            .events
            .into_iter()
            .map(|e| std_abci::Event {
                r#type: e.kind,
                attributes: e.attributes.into_iter().map(attribute).collect(),
            })
            .collect();
        let result = SimulateResult {
            data: r.data.into(),
            log: r.log,
            events,
            msg_responses: responses.msg_responses,
        };
        let gas_info = GasInfo {
            gas_wanted: r.gas_wanted,
            gas_used: r.gas_used,
        };
        let response = SimulateResponse {
            gas_info: Some(gas_info),
            result: Some(result),
        };
        Ok(response.encode_to_vec())
    }

    fn contract_query(
        &self,
        state: &QueryState,
        method: &str,
        data: &[u8],
    ) -> Result<Vec<u8>> {
        let request =
            wire::ContractRequest::decode(data).map_err(sdk::invalid_request)?;
        let contract =
            decode_address(&request.address).map_err(sdk::invalid_request)?;
        let info = state.view.get(&keys::contract(&contract))?;
        let info = || {
            info.ok_or_else(|| {
                let address = encode_address(&contract);
                Error::from(
                    wasm::NO_SUCH_CONTRACT.wrap(format!("address {address}")),
                )
            })
        };
        match method {
            "ContractInfo" => {
                let info = ContractInfo::decode(&info()?[..]).map_err(|e| {
                    Error::Node(format!("corrupt contract info: {e}"))
                })?;
                let address = encode_address(&contract);
                let response = wire::ContractInfoResponse {
                    address,
                    contract_info: Some(info),
                };
                Ok(response.encode_to_vec())
            }
            "RawContractState" => {
                info()?;
                let key =
                    [keys::contract_store(&contract), request.data].concat();
                let data = state.view.get(&key)?.unwrap_or_default();
                Ok(wire::DataResponse { data }.encode_to_vec())
            }
            "SmartContractState" => {
                validate_contract_json(&request.data).map_err(|_| {
                    status("InvalidArgument", "invalid query data")
                })?;
                let mut gas = TxGas::finite(QUERY_GAS);
                let mut store = Overlay::new(&*state.view as &dyn KvRead);
                let run = &mut State {
                    store: &mut store,
                    gas: &mut gas,
                    events: &mut Vec::new(),
                };
                let answer = self.modules.wasm.query_smart(
                    &Ctx::new(&state.ctx),
                    run,
                    &contract,
                    &request.data,
                );
                let data = answer.map_err(|e| match Error::from(e) {
                    Error::OutOfGas => sdk::out_of_gas(format!(
                        "out of gas; gasWanted: {QUERY_GAS}, gasUsed: {}",
                        gas.used()
                    ))
                    .into(),
                    e => e,
                })?;
                Ok(wire::DataResponse { data }.encode_to_vec())
            }
            _ => Err(sdk::unknown_request(format!(
                "unknown wasm query: {method}"
            ))
            .into()),
        }
    }

    /// ABCI `Query`. It reports every failure in the response, because a query
    /// must never stop the node.
    pub(crate) fn answer(&self, request: RequestQuery) -> ResponseQuery {
        let run = || -> Result<(u64, Vec<u8>)> {
            let height = u64::try_from(request.height).map_err(|_| {
                sdk::invalid_request("cannot query with height < 0")
            })?;
            if request.prove {
                return Err(
                    sdk::invalid_request("proofs are not supported").into()
                );
            }
            let tip = self.state_at(None)?;
            let state = match height {
                0 => tip,
                h if h > tip.view.height() => {
                    return Err(Error::Abci {
                        codespace: "sdk".into(),
                        code: 26,
                        log: "cannot query with height in the future; please provide a valid height: invalid height".into(),
                    })
                }
                h => self.state_at(Some(h))?,
            };
            let value = self
                .grpc(&state, &request.path, &request.data)
                .map_err(queries::as_go_reports)?;
            Ok((state.view.height(), value))
        };
        let result = catch_unwind(AssertUnwindSafe(run))
            .unwrap_or_else(|_| Err(sdk::panicked("the query failed").into()));
        let failed = |codespace, code, log| ResponseQuery {
            codespace,
            code,
            log,
            height: request.height,
            ..Default::default()
        };
        match result {
            Ok((height, value)) => ResponseQuery {
                height: height as i64,
                value: value.into(),
                ..Default::default()
            },
            Err(Error::Abci {
                codespace,
                code,
                log,
            }) => failed(codespace, code, log),
            Err(Error::OutOfGas) => {
                failed("sdk".into(), 11, "out of gas".into())
            }
            Err(Error::Node(log)) => failed("undefined".into(), 1, log),
        }
    }
}
