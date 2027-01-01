//! Queries the host answers for system contracts.
use crate::cw::{CustomQuery, QuerierWrapper, QueryRequest, StdResult};
use crate::cw_schema::cw_serde;

pub const STAKING_ROLE: &str = "x/staking";
pub const SLASHING_ROLE: &str = "x/slashing";

#[cw_serde]
pub enum HostQuery {
    /// The address registered for `role`, or null. Look it up on every call,
    /// because an upgrade can register another address.
    XContract { role: String },
}

impl CustomQuery for HostQuery {}

/// The contract registered for `role`, if any.
pub fn x_contract(
    querier: QuerierWrapper<HostQuery>,
    role: &str,
) -> StdResult<Option<String>> {
    querier.query(&QueryRequest::Custom(HostQuery::XContract {
        role: role.to_string(),
    }))
}
