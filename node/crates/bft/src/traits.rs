//! Traits between crates that must build without each other.

use nibiru_bft_types::proto::abci::ExecTxResult;
use nibiru_bft_types::{Bytes, Evidence, Proposal, PublicKey, State, Vote};

pub type BoxError = Box<dyn std::error::Error + Send + Sync>;
pub type Result<T> = std::result::Result<T, BoxError>;

/// Signs for one validator, and refuses to sign two different things for the
/// same height, round and step. Go's `PrivValidator`.
///
/// Asked again for something it already signed, it returns the same signature
/// and sets the timestamp it signed then. The caller must use the message as
/// it comes back.
pub trait Signer: Send {
    fn public_key(&mut self) -> Result<PublicKey>;

    /// Fills in `signature`, and `extension_signature` on a precommit for a
    /// block. The signer's state is on disk before this returns.
    fn sign_vote(&mut self, chain_id: &str, vote: &mut Vote) -> Result<()>;

    fn sign_proposal(
        &mut self,
        chain_id: &str,
        proposal: &mut Proposal,
    ) -> Result<()>;
}

/// What the block executor needs from the mempool.
pub trait TxPool: Send + Sync {
    /// Waits for running `CheckTx` calls and holds back new ones until the
    /// guard is dropped. The executor holds it from before FinalizeBlock until
    /// after `update`, because FinalizeBlock changes the state that `CheckTx`
    /// reads.
    fn lock(&self) -> Box<dyn TxPoolGuard + '_>;

    /// The first transactions that fit both limits, in pool order. A negative
    /// limit means none. Leaves them in the pool.
    fn reap(&self, max_bytes: i64, max_gas: i64) -> Vec<Bytes>;
}

pub trait TxPoolGuard {
    /// Drops the block's transactions, applies the new limits and checks the
    /// rest again. Call it after the application's Commit. `results` matches
    /// `txs` one to one.
    fn update(
        &mut self,
        height: i64,
        txs: &[Bytes],
        results: &[ExecTxResult],
        limits: TxLimits,
    ) -> Result<()>;
}

/// Limits for one transaction, from the consensus parameters.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct TxLimits {
    pub max_bytes: i64,
    /// -1 means no limit.
    pub max_gas: i64,
}

/// What consensus and the block executor need from the evidence pool.
pub trait EvidencePool: Send + Sync {
    /// Evidence for the next block, and its encoded size. -1 means no limit.
    fn pending(&self, max_bytes: i64) -> (Vec<Evidence>, i64);

    /// Whether a proposed block may contain this evidence: valid, not expired,
    /// not committed before and not listed twice.
    fn check(&self, evidence: &[Evidence]) -> Result<()>;

    /// Call after each block with the new state and the block's evidence.
    fn update(&self, state: &State, committed: &[Evidence]);

    /// Two different votes by one validator. The pool turns them into evidence
    /// at the next `update`, when their height is finished.
    fn report_conflicting_votes(&self, first: Vote, second: Vote);
}
