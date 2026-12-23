//! The hook sees every opcode, changes nothing, and can end a run.

use crate::exec::transact_with;
use crate::hook::{Enter, Exit, Hook};
use crate::vectors_test::{batch, config, vectors, Block, Records, Tx};
use crate::{transact, transact_until, BlockConfig, Message, MessageError, Sdb};
use nibiru_node_store::apply;
use nibiru_node_types::{Error, MemStore, Result};
use revm::handler::EthFrame;
use revm::interpreter::InstructionResult;
use revm::primitives::address;
use serde::Deserialize;
use std::time::{Duration, Instant};

#[derive(Deserialize)]
struct File {
    block: Block,
    state: Records,
    txs: Vec<Tx>,
}

fn scenarios() -> (File, MemStore) {
    let file: File = serde_json::from_str(&vectors("scenarios.json")).unwrap();
    let mut state = MemStore::default();
    apply(batch(&file.state), &mut state).unwrap();
    (file, state)
}

#[derive(Default)]
struct Counter {
    messages: i32,
    calls: i32,
    before: u32,
    after: u32,
    stop_at: Option<u32>,
}

impl Hook for Counter {
    fn tx_start(&mut self, _: u64) {
        self.messages += 1;
    }
    fn tx_end(&mut self, _: u64) {
        self.messages -= 1;
    }
    fn enter(&mut self, _: Enter<'_>) {
        self.calls += 1;
    }
    fn exit(&mut self, _: Exit<'_>) {
        self.calls -= 1;
    }
    fn before(
        &mut self,
        _: &EthFrame,
        _: &mut Sdb<'_>,
        _: u64,
    ) -> Result<Option<String>> {
        self.before += 1;
        if self.stop_at == Some(self.before) {
            return Err(Error::OutOfGas { used: 7, limit: 5 });
        }
        Ok(None)
    }
    fn after(
        &mut self,
        _: &EthFrame,
        _: &mut Sdb<'_>,
        _: std::result::Result<(), InstructionResult>,
    ) -> Result<()> {
        self.after += 1;
        Ok(())
    }
}

#[test]
fn a_hook_changes_no_result() {
    let (file, mut state) = scenarios();
    let block = config(&file.block, &[], true);
    let mut steps = 0;
    for tx in &file.txs {
        let msg = tx.message();
        let plain = transact(&state, &block, &msg, &mut None).unwrap();
        let mut seen = Counter::default();
        let hooked = transact_with(
            &state,
            &block,
            &msg,
            &mut None,
            Some(&mut seen),
            None,
        )
        .unwrap();
        assert_eq!(format!("{plain:?}"), format!("{hooked:?}"), "{}", tx.name);
        assert_eq!((seen.messages, seen.calls), (0, 0), "{}", tx.name);
        assert_eq!(seen.before, seen.after, "{}", tx.name);
        steps += seen.before;
        apply(batch(&tx.diff), &mut state).unwrap();
    }
    assert!(steps > 1_000, "{steps}");
}

#[test]
fn an_error_of_the_hook_reaches_the_caller_unchanged() {
    let (file, state) = scenarios();
    let block = config(&file.block, &[], true);
    let tx = file
        .txs
        .iter()
        .find(|t| t.name == "caught failures")
        .unwrap();
    // The first opcode, and one inside an inner call.
    for stop_at in [1, 12] {
        let mut hook = Counter {
            stop_at: Some(stop_at),
            ..Default::default()
        };
        let got = transact_with(
            &state,
            &block,
            &tx.message(),
            &mut None,
            Some(&mut hook),
            None,
        );
        assert!(
            matches!(
                got,
                Err(MessageError::Node(Error::OutOfGas { used: 7, limit: 5 }))
            ),
            "{got:?}"
        );
    }
}

/// JUMPDEST PUSH0 JUMP as init code: it repeats until its gas is gone.
fn repeats() -> Message {
    Message {
        from: address!("00000000000000000000000000000000000a11ce"),
        gas_limit: 1_000_000,
        data: vec![0x5b, 0x5f, 0x56].into(),
        ..Default::default()
    }
}

#[test]
fn a_run_stops_at_its_deadline() {
    let (file, state) = scenarios();
    let block: BlockConfig<'_> = config(&file.block, &[], true);
    let run = |deadline| {
        transact_until(&state, &block, &repeats(), &mut None, deadline)
    };
    let past = run(Instant::now());
    assert!(matches!(past, Err(MessageError::Deadline)), "{past:?}");
    // With time left, the result is that of a run without a deadline.
    let ample = run(Instant::now() + Duration::from_secs(600)).unwrap();
    let plain = transact(&state, &block, &repeats(), &mut None).unwrap();
    assert_eq!(format!("{ample:?}"), format!("{plain:?}"));
}
