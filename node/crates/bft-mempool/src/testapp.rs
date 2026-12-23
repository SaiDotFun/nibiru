use std::collections::HashSet;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering::SeqCst};
use std::sync::Mutex;
use std::time::Duration;

use nibiru_bft_types::proto::abci::*;
use nibiru_bft_types::Bytes;
use nibiru_node_abci::Application;
use nibiru_node_types::Error;

type Result<T> = std::result::Result<T, Error>;

/// Every transaction wants one gas, and is valid unless listed.
#[derive(Default)]
pub struct App {
    pub invalid: Mutex<HashSet<Bytes>>,
    pub checked: AtomicUsize,
    /// Set while a block is applied: no new transaction may be checked.
    pub in_block: AtomicBool,
    /// Set to fail each check, as when the connection to it is lost.
    pub fails: AtomicBool,
    pub slow: Option<Duration>,
}

impl Application for App {
    fn check_tx(&self, request: RequestCheckTx) -> Result<ResponseCheckTx> {
        let new = request.r#type == i32::from(CheckTxType::New);
        assert!(!(new && self.in_block.load(SeqCst)), "checked in a block");
        self.checked.fetch_add(1, SeqCst);
        if self.fails.load(SeqCst) {
            return Err(Error::Store("the disk is full".into()));
        }
        if let Some(slow) = self.slow {
            std::thread::sleep(slow);
        }
        let invalid = self.invalid.lock().unwrap().contains(&request.tx);
        Ok(ResponseCheckTx {
            code: invalid.into(),
            gas_wanted: 1,
            ..Default::default()
        })
    }

    fn info(&self, _: RequestInfo) -> Result<ResponseInfo> {
        unimplemented!()
    }
    fn query(&self, _: RequestQuery) -> Result<ResponseQuery> {
        unimplemented!()
    }
    fn init_chain(&self, _: RequestInitChain) -> Result<ResponseInitChain> {
        unimplemented!()
    }
    fn finalize_block(
        &self,
        _: RequestFinalizeBlock,
    ) -> Result<ResponseFinalizeBlock> {
        unimplemented!()
    }
    fn commit(&self, _: RequestCommit) -> Result<ResponseCommit> {
        unimplemented!()
    }
}
