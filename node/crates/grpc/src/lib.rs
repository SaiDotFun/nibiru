//! The node's Cosmos queries, over gRPC and REST.
//!
//! [`methods`] lists every method served. The application answers a module's
//! query from the same path and bytes that the client sent, so serving another
//! one takes a line in that table. Only transactions, blocks and node status
//! have code here, in [`service`].
//!
//! REST paths and JSON come from the `.proto` files, like Go's.

mod from_json;
mod grpc;
mod json;
mod methods;
mod request;
mod rest;
mod service;

#[cfg(test)]
mod go_test;
#[cfg(test)]
mod limits_test;

pub use from_json::from_json;
pub use grpc::serve_grpc;
pub use json::to_json;
pub use methods::{Method, Native, METHODS, POOL};
pub use nibiru_std::proto::cosmos::base::tendermint::v1beta1::VersionInfo;
pub use rest::serve_rest;
pub use service::{Reply, Service};

/// The request and response header that names the block a query reads.
const HEIGHT_HEADER: &str = "x-cosmos-block-height";
