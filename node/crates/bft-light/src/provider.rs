use nibiru_bft_types::{ConsensusParams, LightBlock};

/// A node that the client asks. It may lie.
pub trait Provider: Send {
    /// Names the node in logs.
    fn name(&self) -> &str;

    /// The block at `height`, or the latest one. The parts agree with each
    /// other, but the signatures are not verified.
    fn light_block(
        &self,
        height: Option<i64>,
    ) -> Result<LightBlock, ProviderError>;

    fn consensus_params(
        &self,
        height: i64,
    ) -> Result<ConsensusParams, ProviderError>;
}

#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
pub enum ProviderError {
    #[error("the node has not reached this height")]
    HeightTooHigh,
    #[error("the node does not have this block any more")]
    NotFound,
    #[error("no response: {0}")]
    NoResponse(String),
    /// The only error that proves the node wrong, so the client drops it.
    #[error("bad response: {0}")]
    Bad(String),
}
