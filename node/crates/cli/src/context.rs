//! The connection to a node, and printing its answers.

use std::sync::Arc;
use std::time::Duration;

use anyhow::{anyhow, bail, ensure, Context, Result};
use bytes::Bytes;
use nibiru_bft_types::proto::abci;
use nibiru_node_grpc::{Service, VersionInfo, METHODS};
use nibiru_node_rpc::{ChainBackend, GoNode};
use nibiru_std::proto::cosmos::tx::v1beta1::{BroadcastTxRequest, GetTxRequest};
use prost::Message;
use serde_json::value::RawValue;
use serde_json::Value;

use crate::io::Io;
use crate::output::json_to_yaml;
use crate::proto_json::{descriptor, from_json};

pub const TX_RESPONSE: &str = "cosmos.base.abci.v1beta1.TxResponse";
const TIMEOUT: Duration = Duration::from_secs(60);

pub struct Client {
    node: Arc<GoNode>,
    service: Service,
}

/// A query that the application refused.
pub struct Refused {
    /// The node has not finished the block that the query needs.
    pub commit_pending: bool,
    pub message: String,
}

impl Client {
    pub fn connect(uri: &str) -> Result<Self> {
        let url = match uri.split_once("://") {
            Some(("tcp", rest)) => format!("http://{rest}"),
            Some(("http" | "https", _)) => uri.into(),
            Some((scheme, _)) => bail!("unsupported node address scheme {scheme}"),
            None => format!("http://{uri}"),
        };
        let node = Arc::new(GoNode::connect(&url).map_err(|e| anyhow!("{e}"))?);
        let service = Service::new(node.clone(), VersionInfo::default(), 1, TIMEOUT);
        Ok(Self { node, service })
    }

    /// Calls a method of the consensus RPC.
    pub fn rpc(&self, method: &str, params: Value) -> Result<Box<RawValue>> {
        self.node.call(method, params).map_err(|e| anyhow!("{e}"))
    }

    /// Calls a gRPC method through the application's ABCI query, as Go's client
    /// does. The outer error is one of the connection.
    pub fn try_query(
        &self,
        path: &str,
        request: Vec<u8>,
        height: i64,
    ) -> Result<Result<Bytes, Refused>> {
        let request = abci::RequestQuery {
            path: path.into(),
            data: request.into(),
            height,
            prove: false,
        };
        let response = self.node.query(request).map_err(|e| anyhow!("{e}"))?;
        if response.code == 0 {
            return Ok(Ok(response.value));
        }
        let commit_pending = response.codespace == "sdk" && response.code == 42;
        let name = match response.code {
            _ if commit_pending => "Aborted",
            18 => "InvalidArgument",
            4 => "Unauthenticated",
            22 => "NotFound",
            _ => "Unknown",
        };
        let message = format!("rpc error: code = {name} desc = {}", response.log);
        Ok(Err(Refused { commit_pending, message }))
    }

    pub fn query(&self, path: &str, request: Vec<u8>, height: i64) -> Result<Bytes> {
        self.try_query(path, request, height)?.map_err(|e| anyhow!(e.message))
    }

    /// Like `query`, for a JSON request. Returns the name and bytes of the
    /// response message.
    pub fn query_json(&self, path: &str, request: &str, height: i64) -> Result<(String, Bytes)> {
        let (service, method) = path
            .trim_start_matches('/')
            .split_once('/')
            .context("a path has a service and a method")?;
        let method = nibiru_node_grpc::POOL
            .get_service_by_name(service)
            .and_then(|s| s.methods().find(|m| m.name() == method))
            .with_context(|| format!("unknown query {path}"))?;
        let request = from_json(method.input().full_name(), request)?;
        let response = self.query(path, request, height)?;
        Ok((method.output().full_name().into(), response))
    }

    /// The account's number and sequence.
    pub fn account(&self, address: &[u8]) -> Result<(u64, u64)> {
        let account = self.account_json(address, 0)?;
        let mut account: Value = serde_json::from_str(&account)?;
        // Vesting, module and Ethereum accounts wrap the basic one.
        while let Some(key) =
            ["base_vesting_account", "base_account"].iter().find(|k| account.get(k).is_some())
        {
            account = account[*key].take();
        }
        let number = |key: &str| {
            account[key]
                .as_str()
                .and_then(|n| n.parse().ok())
                .with_context(|| format!("the account has no {key}"))
        };
        Ok((number("account_number")?, number("sequence")?))
    }

    pub fn account_json(&self, address: &[u8], height: i64) -> Result<String> {
        #[derive(Clone, PartialEq, Message)]
        struct Response {
            #[prost(bytes = "vec", tag = "1")]
            account: Vec<u8>,
        }
        let address = nibiru_node_fees::bech32_address(address);
        let request = serde_json::json!({ "address": address }).to_string();
        let (_, response) =
            self.query_json("/cosmos.auth.v1beta1.Query/Account", &request, height)?;
        to_json("google.protobuf.Any", &Response::decode(response)?.account)
    }

    /// Returns an encoded `TxResponse`. A refusal by the mempool is one too.
    pub fn broadcast(&self, tx: Vec<u8>, mode: &str) -> Result<Vec<u8>> {
        let mode = match mode {
            "sync" => 2,
            "async" => 3,
            _ => bail!("unsupported return type {mode}; supported types: sync, async"),
        };
        let request = BroadcastTxRequest { tx_bytes: tx.into(), mode };
        let method = "/cosmos.tx.v1beta1.Service/BroadcastTx";
        Ok(self.native::<OnlyResponse>(method, request.encode_to_vec())?.tx_response)
    }

    /// Returns an encoded `TxResponse`.
    pub fn tx(&self, hash: &str) -> Result<Vec<u8>> {
        let request = GetTxRequest { hash: hash.into() };
        let method = "/cosmos.tx.v1beta1.Service/GetTx";
        Ok(self.native::<FoundResponse>(method, request.encode_to_vec())?.tx_response)
    }

    /// Calls a method that the gRPC server answers without the application.
    fn native<T: Message + Default>(&self, path: &str, request: Vec<u8>) -> Result<T> {
        let method = METHODS
            .iter()
            .find(|m| m.path == path)
            .with_context(|| format!("unknown method {path}"))?;
        let reply = self
            .service
            .call(method, request.into(), None)
            .map_err(|status| anyhow!("{}", status.message()))?;
        Ok(T::decode(reply.body)?)
    }
}

#[derive(Clone, PartialEq, Message)]
struct OnlyResponse {
    #[prost(bytes = "vec", tag = "1")]
    tx_response: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
struct FoundResponse {
    #[prost(bytes = "vec", tag = "2")]
    tx_response: Vec<u8>,
}

/// The JSON of an encoded message, given its full name.
pub fn to_json(name: &str, bytes: &[u8]) -> Result<String> {
    nibiru_node_grpc::to_json(&descriptor(name)?, bytes).map_err(anyhow::Error::msg)
}

/// Prints JSON as it is, or as YAML in the text format.
pub fn print_json(json: &str, format: &str, io: &mut Io) -> Result<()> {
    if format == "text" {
        write!(io.out, "{}", json_to_yaml(json)?)?;
    } else {
        writeln!(io.out, "{json}")?;
    }
    Ok(())
}

pub fn print_proto(name: &str, bytes: &[u8], format: &str, io: &mut Io) -> Result<()> {
    print_json(&to_json(name, bytes)?, format, io)
}

/// Flags take these two. Other text would silently mean JSON in Go.
pub fn check_format(format: &str) -> Result<()> {
    ensure!(matches!(format, "text" | "json"), "invalid output format {format}");
    Ok(())
}
