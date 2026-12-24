//! Makes blocks for one process, in place of a consensus engine.

use std::sync::Arc;

use bytes::Bytes;
use nibiru_bft_proto::types::ConsensusParams;
use nibiru_bft_types::{
    merkle::sha256, results_hash, txs_hash, Header, Time, Version,
};
use nibiru_node_abci::{abci::*, Application};
use nibiru_node_types::{Error, KvRead, Result, StateStore};

use crate::block::header;
use crate::NodeApp;

/// Feeds an application the calls that consensus would make, in the same order.
/// For development and tests: nobody signs or checks the blocks.
pub struct LocalChain {
    app: Arc<NodeApp>,
    chain_id: String,
    last_results: Bytes,
}

impl LocalChain {
    /// Starts a chain, or goes on with the one that `app` holds.
    pub fn start(
        app: Arc<NodeApp>,
        chain_id: &str,
        time_unix_nanos: i64,
        consensus_params: ConsensusParams,
        app_state: Vec<u8>,
    ) -> Result<Self> {
        if app.store().height() == 0 {
            app.init_chain(RequestInitChain {
                time: Some(Time::from_unix_nanos(time_unix_nanos).into()),
                chain_id: chain_id.into(),
                consensus_params: Some(consensus_params),
                app_state_bytes: app_state.into(),
                initial_height: 1,
                ..Default::default()
            })?;
        }
        Ok(Self {
            app,
            chain_id: chain_id.into(),
            last_results: Bytes::new(),
        })
    }

    /// Runs and commits one block.
    pub fn produce(
        &mut self,
        time_unix_nanos: i64,
        txs: Vec<Bytes>,
    ) -> Result<ResponseFinalizeBlock> {
        let store = self.app.store();
        let height = store.height() as i64 + 1;
        let app_hash = match height {
            1 => sha256(b"").to_vec(),
            _ => store.app_hash().to_vec(),
        };
        let validators_hash =
            Bytes::copy_from_slice(&sha256(self.chain_id.as_bytes()));
        let mut block = Header {
            version: Version { block: 11, app: 0 },
            chain_id: self.chain_id.clone().into(),
            height,
            time: Time::from_unix_nanos(time_unix_nanos),
            data_hash: txs_hash(&txs),
            validators_hash: validators_hash.clone(),
            next_validators_hash: validators_hash.clone(),
            app_hash: app_hash.into(),
            last_results_hash: self.last_results.clone(),
            proposer_address: validators_hash.slice(..20),
            ..Default::default()
        };
        let last = store.latest()?;
        if let Some(last) = header(&last as &dyn KvRead, last.height())? {
            let last = Header::try_from(last)
                .map_err(|e| Error::Store(e.to_string()))?;
            block.last_block_id.hash = last.hash();
        }
        let response = self.app.finalize_block(RequestFinalizeBlock {
            txs,
            hash: block.hash(),
            height,
            time: Some(block.time.into()),
            next_validators_hash: block.next_validators_hash.clone(),
            proposer_address: block.proposer_address.clone(),
            header: Some((&block).into()),
            ..Default::default()
        })?;
        self.last_results = results_hash(&response.tx_results);
        self.app.commit(RequestCommit {})?;
        Ok(response)
    }
}
