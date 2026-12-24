//! This node as one of three validators, the others being Go nodes. A block
//! needs all three votes. Needs `go`.

use std::io::{BufRead, BufReader, Lines};
use std::path::Path;
use std::process::{Child, ChildStdin, ChildStdout, Command, Stdio};
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft::Signer;
use nibiru_bft_p2p::NetAddress;
use nibiru_bft_state::{handshake, Executor, Genesis, SocketClient, Store};
use nibiru_bft_types::{BlockIdFlag, Bytes};
use nibiru_bft_wal::FileSigner;
use tokio::sync::oneshot;
use tokio::task::spawn_blocking;
use tokio::time::timeout;

use crate::reactor::tests::{connect, Net, MINUTE};
use crate::test_locks::spawn;
use crate::testing::{config, NoEvidence, Pool};
use crate::{Driver, GossipConfig, Parts, Reactor};

struct GoValidators {
    process: Child,
    stdin: Option<ChildStdin>,
    lines: Option<Lines<BufReader<ChildStdout>>>,
}

impl GoValidators {
    fn start(home: &Path) -> Self {
        let mut go = Command::new("go");
        go.args(["run", "./node/crates/bft-reactor/testdata/govalidators"])
            .arg(home)
            .current_dir(concat!(env!("CARGO_MANIFEST_DIR"), "/../../.."))
            .stdin(Stdio::piped())
            .stdout(Stdio::piped());
        let mut process = spawn(&mut go).expect("this test needs `go`");
        let lines = BufReader::new(process.stdout.take().unwrap()).lines();
        Self {
            stdin: process.stdin.take(),
            process,
            lines: Some(lines),
        }
    }

    async fn line(&mut self) -> String {
        let mut lines = self.lines.take().unwrap();
        let read = spawn_blocking(move || (lines.next(), lines));
        let (line, lines) = timeout(MINUTE, read)
            .await
            .expect("no block for a minute")
            .unwrap();
        self.lines = Some(lines);
        line.expect("the Go validators stopped").unwrap()
    }
}

impl Drop for GoValidators {
    fn drop(&mut self) {
        drop(self.stdin.take());
        let _ = self.process.wait();
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn makes_blocks_with_go_validators() {
    let home = tempfile::tempdir().unwrap();
    let path = |name| home.path().join(name);
    let mut go = GoValidators::start(home.path());
    let mut peers = vec![];
    for address in go.line().await.split(' ') {
        peers.push(NetAddress::resolve(address).await.unwrap());
    }
    let genesis =
        Genesis::from_json(&std::fs::read(path("genesis.json")).unwrap())
            .unwrap();
    let store = Arc::new(Store::open(&path("db")).unwrap());
    let mut blocks: Vec<String> = vec![];

    // The second time, it goes on from its files.
    // Another peer key, because Go may still hold the old connection.
    for (seed, until) in [(1, 8), (2, 16)] {
        let app = SocketClient::connect(&format!(
            "unix://{}",
            path("app.sock").display()
        ));
        let app = Arc::new(app.unwrap());
        let state = handshake(&*app, &store, &genesis).unwrap();
        let executor = Executor::new(
            app,
            store.clone(),
            Arc::new(Pool),
            Arc::new(NoEvidence),
            None,
        );
        let signer =
            FileSigner::load(&path("key.json"), &path("state.json")).unwrap();

        let Net { switch, events, .. } = connect(seed, &peers).await;
        let reactor = Reactor::new(
            GossipConfig::default(),
            1,
            switch.clone(),
            store.clone(),
        );
        let (send, start) = oneshot::channel();
        tokio::spawn(reactor.clone().run(events, start));
        let parts = Parts {
            log: path("wal"),
            store: store.clone(),
            executor: Arc::new(executor),
            signer: Some(Box::new(signer)),
            evidence: Arc::new(NoEvidence),
            listener: reactor.listener(),
        };
        let (driver, inbox) =
            Driver::new(config(Duration::from_millis(100)), state, parts)
                .unwrap();
        assert!(send.send(inbox).is_ok());
        let runtime = tokio::runtime::Handle::current();
        let thread = std::thread::spawn(move || driver.run(&runtime));

        while blocks.len() < until {
            blocks.push(go.line().await);
        }
        while store.height().unwrap() < until as i64 {
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
        switch.stop().await;
        spawn_blocking(|| thread.join().unwrap())
            .await
            .unwrap()
            .unwrap();
    }

    let mut signer =
        FileSigner::load(&path("key.json"), &path("state.json")).unwrap();
    let me = Bytes::copy_from_slice(&signer.public_key().unwrap().address());
    let hex = |bytes: &[u8]| {
        bytes.iter().map(|b| format!("{b:02X}")).collect::<String>()
    };
    let (mut proposed, mut several_parts) = (0, 0);
    for (height, block) in (1..).zip(&blocks) {
        let meta = store.meta(height).unwrap().unwrap();
        let id = &meta.block_id;
        assert_eq!(
            *block,
            format!("{height} {} {}", hex(&id.hash), hex(&id.parts.hash))
        );
        proposed += i32::from(meta.header.proposer_address == me);
        several_parts += i32::from(id.parts.total > 1);
        // Everyone's signature is in the commit, or there would be none.
        let commit = store.seen_commit(height).unwrap().unwrap();
        assert!(commit
            .signatures
            .iter()
            .all(|sig| sig.flag == BlockIdFlag::Commit));
    }
    assert!(proposed > 0, "Go accepted no block of ours");
    assert!(several_parts > 0, "no block had more than one part");
}
