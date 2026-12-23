//! The methods this server answers, and how REST paths map to them.

use std::sync::LazyLock;

use prost_reflect::{DescriptorPool, DynamicMessage, MethodDescriptor, Value};

/// Every method that sai-web, sai-keeper, sai-perps, nibi-web, open-sai,
/// ts-sdk or Heart Monitor calls. The application answers all of them through
/// its ABCI query, except those in [`Native`].
const SERVED: &[(&str, &[&str])] = &[
    ("cosmos.auth.v1beta1.Query", &["Account"]),
    ("cosmos.bank.v1beta1.Query", &["Balance", "AllBalances", "DenomsMetadata"]),
    ("cosmos.tx.v1beta1.Service", &["Simulate", "GetTx", "BroadcastTx"]),
    (
        "cosmwasm.wasm.v1.Query",
        &[
            "ContractInfo",
            "AllContractState",
            "RawContractState",
            "SmartContractState",
            "Codes",
        ],
    ),
    // `GetLatestBlock` is before `GetBlockByHeight`, whose path also matches.
    (
        "cosmos.base.tendermint.v1beta1.Service",
        &["GetNodeInfo", "GetSyncing", "GetLatestBlock", "GetBlockByHeight"],
    ),
    (
        "cosmos.staking.v1beta1.Query",
        &[
            "Validators",
            "ValidatorDelegations",
            "ValidatorUnbondingDelegations",
            "DelegatorDelegations",
            "DelegatorUnbondingDelegations",
            "Redelegations",
            "Pool",
        ],
    ),
    ("cosmos.gov.v1.Query", &["Proposals"]),
    ("nibiru.inflation.v1.Query", &["Period", "Params"]),
    ("eth.evm.v1.Query", &["FunTokenMapping"]),
    ("nibiru.sudo.v1.Query", &["QueryZeroGasActors"]),
];

/// Methods that need blocks, the mempool or the node's status.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Native {
    GetTx,
    BroadcastTx,
    NodeInfo,
    Syncing,
    LatestBlock,
    BlockByHeight,
}

pub struct Method {
    /// The gRPC path, which is also the ABCI query path.
    pub path: String,
    pub native: Option<Native>,
    pub descriptor: MethodDescriptor,
    pub routes: Vec<Route>,
}

pub struct Route {
    /// `POST` with a JSON body, or `GET` with query parameters.
    pub post: bool,
    segments: Vec<Segment>,
}

enum Segment {
    Literal(String),
    Field(String),
}

pub static POOL: LazyLock<DescriptorPool> = LazyLock::new(|| {
    let bytes = include_bytes!(concat!(env!("OUT_DIR"), "/descriptors.bin"));
    DescriptorPool::decode(&bytes[..]).expect("written by build.rs")
});

pub static METHODS: LazyLock<Vec<Method>> = LazyLock::new(|| {
    SERVED
        .iter()
        .flat_map(|(service, names)| names.iter().map(move |name| method(service, name)))
        .collect()
});

pub fn by_path(path: &str) -> Option<&'static Method> {
    METHODS.iter().find(|m| m.path == path)
}

/// The first method whose route matches, and the fields bound by its path.
pub fn by_route(post: bool, path: &str) -> Option<(&'static Method, Vec<(&'static str, String)>)> {
    let parts: Vec<&str> = path.strip_prefix('/')?.split('/').collect();
    METHODS.iter().find_map(|m| {
        let fields = m
            .routes
            .iter()
            .filter(|r| r.post == post)
            .find_map(|r| r.matches(&parts))?;
        Some((m, fields))
    })
}

fn method(service: &str, name: &str) -> Method {
    let path = format!("/{service}/{name}");
    let descriptor = POOL
        .get_service_by_name(service)
        .and_then(|s| s.methods().find(|m| m.name() == name))
        .unwrap_or_else(|| panic!("{path} is not in the .proto files"));
    let native = match (service, name) {
        ("cosmos.tx.v1beta1.Service", "GetTx") => Some(Native::GetTx),
        ("cosmos.tx.v1beta1.Service", "BroadcastTx") => Some(Native::BroadcastTx),
        (_, "GetNodeInfo") => Some(Native::NodeInfo),
        (_, "GetSyncing") => Some(Native::Syncing),
        (_, "GetLatestBlock") => Some(Native::LatestBlock),
        (_, "GetBlockByHeight") => Some(Native::BlockByHeight),
        _ => None,
    };
    let http = POOL
        .get_extension_by_name("google.api.http")
        .expect("annotations.proto is compiled in");
    let options = descriptor.options();
    let mut routes = Vec::new();
    if options.has_extension(&http) {
        if let Value::Message(rule) = options.get_extension(&http).as_ref() {
            add_routes(rule, &mut routes);
        }
    }
    Method { path, native, descriptor, routes }
}

fn add_routes(rule: &DynamicMessage, routes: &mut Vec<Route>) {
    for (verb, post) in [("get", false), ("post", true)] {
        let field = rule.get_field_by_name(verb);
        let path = field.as_ref().and_then(|v| v.as_str()).unwrap_or_default();
        if let Some(path) = path.strip_prefix('/') {
            let segments = path.split('/').map(|s| {
                match s.strip_prefix('{').and_then(|s| s.strip_suffix('}')) {
                    Some(field) => Segment::Field(field.into()),
                    None => Segment::Literal(s.into()),
                }
            });
            routes.push(Route { post, segments: segments.collect() });
        }
    }
    if let Some(more) = rule.get_field_by_name("additional_bindings") {
        for rule in more.as_list().unwrap_or_default() {
            add_routes(rule.as_message().expect("an HttpRule"), routes);
        }
    }
}

impl Route {
    fn matches(&self, parts: &[&str]) -> Option<Vec<(&str, String)>> {
        if parts.len() != self.segments.len() {
            return None;
        }
        let mut fields = Vec::new();
        for (segment, part) in self.segments.iter().zip(parts) {
            match segment {
                Segment::Literal(text) if text == part => {}
                Segment::Literal(_) => return None,
                Segment::Field(name) => fields.push((name.as_str(), part.to_string())),
            }
        }
        Some(fields)
    }
}
