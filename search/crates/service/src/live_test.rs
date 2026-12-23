use std::io::{BufRead, BufReader, Write};
use std::os::unix::net::{UnixListener, UnixStream};
use std::path::Path;
use std::sync::atomic::AtomicU64;
use std::sync::Mutex;

use nibiru_search_backfill::{run, Config};
use nibiru_search_feed::Frame;
use nibiru_search_store::{Fjall, Store};
use nibiru_search_types::{Attribute, Event, Position, SearchStore, TxRecord};

use super::*;

const QUICK: Patience = Patience {
    late: Duration::from_millis(200),
    retry: Duration::from_millis(200),
};

fn block(height: u64) -> BlockRecord {
    let bytes = height.to_be_bytes().to_vec();
    BlockRecord {
        chain_id: "test-1".into(),
        height,
        time_unix_nanos: 0,
        hash: [height as u8; 32],
        parent_hash: [height as u8 - 1; 32],
        txs: vec![TxRecord {
            index: 0,
            hash: Sha256::digest(&bytes).into(),
            bytes,
            code: 0,
            codespace: String::new(),
            data: vec![],
            log: String::new(),
            info: String::new(),
            gas_wanted: 0,
            gas_used: 0,
            // Some values repeat, so that rows of several heights are joined.
            events: vec![Event {
                kind: "transfer".into(),
                attributes: vec![Attribute {
                    key: "to".into(),
                    value: (height % 3).to_string(),
                    index: true,
                }],
            }],
        }],
        block_events: vec![],
    }
}

/// The height of the chain. RPC serves the blocks below it.
#[derive(Clone)]
struct Rpc {
    tip: Arc<AtomicU64>,
    /// The node has pruned the blocks below this height.
    lowest: u64,
    progress: Arc<Progress>,
    fetched: Arc<Mutex<Vec<u64>>>,
}

impl Rpc {
    fn new(tip: u64) -> Self {
        let rpc = Rpc {
            tip: Arc::default(),
            lowest: 1,
            progress: Arc::default(),
            fetched: Arc::default(),
        };
        rpc.grow(tip);
        rpc
    }

    fn grow(&self, tip: u64) {
        self.tip.store(tip, Relaxed);
        self.progress.saw(tip - 1);
    }
}

impl BlockSource for Rpc {
    fn latest(&mut self) -> Result<u64> {
        Ok(self.tip.load(Relaxed) - 1)
    }

    fn fetch(&mut self, from: u64, max: usize) -> Result<Vec<BlockRecord>> {
        if from < self.lowest {
            return Err(Error::Source(format!(
                "height {from} is not available, lowest height is {}",
                self.lowest
            )));
        }
        let to = (from + max as u64).min(self.tip.load(Relaxed));
        self.fetched.lock().unwrap().extend(from..to);
        Ok((from..to).map(block).collect())
    }
}

/// One client of the node's socket.
struct Client {
    socket: UnixStream,
    from: u64,
}

impl Client {
    fn accept(listener: &UnixListener, tip: u64) -> Self {
        let (mut socket, _) = listener.accept().unwrap();
        socket.write_all(&Frame::Latest(tip).encode()).unwrap();
        let mut hello = String::new();
        BufReader::new(&socket).read_line(&mut hello).unwrap();
        let last: u64 = hello.split(' ').nth(1).unwrap().parse().unwrap();
        Client {
            socket,
            from: last + 1,
        }
    }

    fn send(&mut self, block: BlockRecord) {
        let latest = Frame::Latest(block.height).encode();
        let frames = [latest, Frame::Block(Box::new(block)).encode()].concat();
        self.socket.write_all(&frames).unwrap();
    }
}

/// The service's indexing, on a store in `dir`.
struct Service {
    store: Arc<Store<Fjall>>,
    rpc: Rpc,
    stop: Arc<AtomicBool>,
    confirm: Confirm,
    ended: std::thread::JoinHandle<Result<()>>,
}

impl Service {
    /// `confirming` is the RPC node that blocks are compared with.
    fn start(dir: &Path, rpc: Rpc, confirming: Rpc) -> Self {
        Self::start_with(dir, rpc, vec![confirming], true)
    }

    fn start_with(
        dir: &Path,
        rpc: Rpc,
        confirming: Vec<Rpc>,
        stream: bool,
    ) -> Self {
        let store = Arc::new(open(dir));
        let stop = Arc::new(AtomicBool::new(false));
        let connect =
            |rpc: Rpc| -> Connect<Rpc> { Box::new(move || Ok(rpc.clone())) };
        let sources = confirming.into_iter().map(connect).collect();
        let confirm =
            Confirm::start(store.clone(), sources, stop.clone()).unwrap();
        let mut live: Box<dyn BlockSource + Send> = match stream {
            false => Box::new(Confirming(rpc.clone(), confirm.clone())),
            true => Box::new(LiveSource::new(
                rpc.clone(),
                dir.join("socket"),
                "test-1".into(),
                QUICK,
                rpc.progress.clone(),
                confirm.clone(),
                stop.clone(),
            )),
        };
        let (kept, flag, mut archive) =
            (store.clone(), stop.clone(), rpc.clone());
        let ended = std::thread::spawn(move || {
            let config = Config {
                poll: Duration::from_millis(5),
                ..Config::new("test-1")
            };
            run(&*kept, &mut *live, &mut archive, &config, &flag, &|e| {
                eprintln!("{e}")
            })
        });
        Service {
            store,
            rpc,
            stop,
            confirm,
            ended,
        }
    }

    /// Waits until every block is confirmed, in memory and on disk.
    fn confirms_all(&self) {
        let end = Instant::now() + Duration::from_secs(20);
        while self.confirm.waiting() > 0 {
            self.confirm.failed().unwrap();
            assert!(Instant::now() < end);
            std::thread::sleep(Duration::from_millis(5));
        }
        assert_eq!(self.store.unconfirmed().unwrap(), None);
    }

    /// Waits for the error that ends the indexing.
    fn fails(self) -> Error {
        let failed = self.ended.join().unwrap().unwrap_err();
        self.stop.store(true, Relaxed);
        failed
    }

    /// Waits until every height up to `height` is indexed.
    fn reaches(&self, height: u64) {
        let end = Instant::now() + Duration::from_secs(20);
        while self.store.coverage().unwrap() != [(1, height)] {
            let have = self.store.coverage().unwrap();
            assert!(
                Instant::now() < end,
                "indexed {have:?}, wanted up to {height}"
            );
            std::thread::sleep(Duration::from_millis(5));
        }
    }

    /// Ends the service. The index must hold exactly the chain's blocks.
    fn finish(self, height: u64) {
        self.reaches(height);
        self.stop.store(true, Relaxed);
        let start = Instant::now();
        self.ended.join().unwrap().unwrap();
        // Generous, for a busy machine. A stuck reader would take forever.
        assert!(start.elapsed() < Duration::from_secs(30));
        for height in 1..=height {
            assert_eq!(self.store.block(height).unwrap(), Some(block(height)));
        }
    }
}

/// Threads of a service before this one can hold the index for a moment.
fn open(dir: &Path) -> Store<Fjall> {
    let end = Instant::now() + Duration::from_secs(20);
    loop {
        match Store::open_fjall(dir.join("db"), 1 << 20) {
            Ok(store) => return store,
            Err(e) => assert!(Instant::now() < end, "{e}"),
        }
        std::thread::sleep(Duration::from_millis(20));
    }
}

fn listen(dir: &Path) -> UnixListener {
    UnixListener::bind(dir.join("socket")).unwrap()
}

#[test]
fn the_newest_block_comes_from_the_stream_and_is_confirmed_later() {
    let dir = tempfile::tempdir().unwrap();
    let listener = listen(dir.path());
    let service = Service::start(dir.path(), Rpc::new(5), Rpc::new(5));
    // RPC has blocks 1 to 4 only.
    let mut client = Client::accept(&listener, 5);
    assert_eq!(client.from, 5);
    client.send(block(5));
    service.reaches(5);
    client.send(block(6));
    service.reaches(6);
    assert_eq!(service.confirm.waiting(), 2);
    assert_eq!(service.rpc.fetched.lock().unwrap().iter().max(), Some(&4));
    service.finish(6);
}

#[test]
fn confirmed_blocks_are_no_longer_waiting() {
    let dir = tempfile::tempdir().unwrap();
    let listener = listen(dir.path());
    let rpc = Rpc::new(5);
    let service = Service::start(dir.path(), rpc.clone(), rpc.clone());
    let mut client = Client::accept(&listener, 5);
    client.send(block(5));
    service.reaches(5);
    assert_eq!(service.store.unconfirmed().unwrap(), Some(5));
    rpc.grow(6);
    service.confirms_all();
    service.finish(5);
}

/// Breaks the stream in one way, and checks that RPC delivers the block and
/// that a later connection is used again.
fn survives(breaks: impl FnOnce(Client) -> Option<Client>) {
    let dir = tempfile::tempdir().unwrap();
    let listener = listen(dir.path());
    let rpc = Rpc::new(5);
    let service = Service::start(dir.path(), rpc.clone(), rpc.clone());
    let mut client = Client::accept(&listener, 5);
    client.send(block(5));
    service.reaches(5);
    let held = breaks(client);
    rpc.grow(8);
    service.reaches(7);
    drop(held);
    // The first connections may ask for heights that RPC delivered meanwhile.
    let next = std::thread::spawn(move || loop {
        let mut client = Client::accept(&listener, 8);
        if client.from == 8 {
            client.send(block(8));
            return client;
        }
        for height in client.from..=8 {
            client.send(block(height));
        }
        std::thread::sleep(Duration::from_millis(100));
    });
    service.finish(8);
    drop(next);
}

#[test]
fn survives_a_closed_stream() {
    survives(|_| None);
}

#[test]
fn survives_a_stream_that_ends_inside_a_block() {
    survives(|mut client| {
        let bytes = Frame::Block(Box::new(block(6))).encode();
        client.socket.write_all(&bytes[..bytes.len() / 2]).unwrap();
        None
    });
}

#[test]
fn survives_a_silent_stream() {
    survives(Some);
}

/// A stream that stays open without sending must not keep the service from
/// connecting again.
#[test]
fn a_silent_stream_is_replaced() {
    let dir = tempfile::tempdir().unwrap();
    let listener = listen(dir.path());
    let rpc = Rpc::new(5);
    let service = Service::start(dir.path(), rpc.clone(), rpc.clone());
    let mut silent = Client::accept(&listener, 5);
    silent.send(block(5));
    service.reaches(5);
    rpc.grow(8);
    service.reaches(7);
    let mut client = Client::accept(&listener, 8);
    assert_eq!(client.from, 8);
    client.send(block(8));
    service.finish(8);
    drop(silent);
}

#[test]
fn survives_a_skipped_height() {
    survives(|mut client| {
        client.send(block(7));
        Some(client)
    });
}

#[test]
fn survives_a_refusal() {
    survives(|mut client| {
        client.socket.write_all(&Frame::Pruned(7).encode()).unwrap();
        Some(client)
    });
}

#[test]
fn blocks_that_fail_a_check_are_not_indexed() {
    let changes: [fn(&mut BlockRecord); 4] = [
        |b| b.parent_hash = [99; 32],
        |b| b.chain_id = "other-1".into(),
        |b| b.txs[0].bytes = vec![1],
        |b| b.txs[0].index = 1,
    ];
    for change in changes {
        // `finish` compares every stored block with the chain.
        survives(|mut client| {
            let mut bad = block(6);
            change(&mut bad);
            client.send(bad);
            Some(client)
        });
    }
}

#[test]
fn works_without_a_socket() {
    let dir = tempfile::tempdir().unwrap();
    let rpc = Rpc::new(5);
    let service = Service::start(dir.path(), rpc.clone(), rpc.clone());
    service.reaches(4);
    rpc.grow(9);
    // An index that never saw a stream has no mark, like those of build 8.
    assert_eq!(service.store.unconfirmed().unwrap(), None);
    service.finish(8);
}

#[test]
fn a_block_that_differs_from_rpc_stops_indexing() {
    let dir = tempfile::tempdir().unwrap();
    let listener = listen(dir.path());
    let rpc = Rpc::new(5);
    let service = Service::start(dir.path(), rpc.clone(), rpc.clone());
    let mut client = Client::accept(&listener, 5);
    // The hashes are right. Only the later comparison can find this.
    let mut changed = block(5);
    changed.txs[0].log = "changed".into();
    client.send(changed);
    service.reaches(5);
    rpc.grow(6);
    let ended = service.ended.join().unwrap();
    assert!(matches!(ended, Err(Error::Conflict(5))), "{ended:?}");
}

#[test]
fn the_stream_waits_when_rpc_confirms_nothing() {
    let dir = tempfile::tempdir().unwrap();
    let listener = listen(dir.path());
    // The node that should confirm the blocks stays behind.
    let service = Service::start(dir.path(), Rpc::new(5), Rpc::new(5));
    let mut client = Client::accept(&listener, 5);
    let last = 4 + MAX_UNCONFIRMED;
    for height in 5..=last + 20 {
        client.send(block(height));
    }
    let end = Instant::now() + Duration::from_secs(20);
    while service.confirm.waiting() < MAX_UNCONFIRMED {
        assert!(Instant::now() < end);
        std::thread::sleep(Duration::from_millis(5));
    }
    std::thread::sleep(QUICK.retry * 3);
    assert_eq!(service.confirm.waiting(), MAX_UNCONFIRMED);
    service.stop.store(true, Relaxed);
    service.ended.join().unwrap().unwrap();
}

/// A node can open its socket after the service has started.
#[test]
fn uses_a_socket_that_appears_later() {
    let dir = tempfile::tempdir().unwrap();
    let rpc = Rpc::new(5);
    let service = Service::start(dir.path(), rpc.clone(), rpc.clone());
    service.reaches(4);
    let listener = listen(dir.path());
    let mut client = Client::accept(&listener, 5);
    client.send(block(5));
    // RPC does not have this one yet.
    service.finish(5);
}

type Answers = (Vec<(u64, u64)>, Vec<BlockRecord>, Vec<Vec<Position>>);

/// Everything a search reads: heights, records and positions by value. Each
/// record is also looked up by its transaction hash.
fn answers(store: &Store<Fjall>, top: u64) -> Answers {
    let blocks: Vec<_> = (1..=top)
        .map(|h| store.block(h).unwrap().unwrap())
        .collect();
    for block in &blocks {
        let tx = &block.txs[0];
        let found = store.tx_by_hash(&tx.hash).unwrap();
        assert_eq!(found, Some((block.height, tx.clone())));
    }
    let positions = |value: u64| {
        let found = store.positions(
            "transfer",
            "to",
            &value.to_string(),
            (1, top),
            false,
        );
        found.unwrap().map(Result::unwrap).collect()
    };
    (
        store.coverage().unwrap(),
        blocks,
        (0..3).map(positions).collect(),
    )
}

/// Two blocks from the stream, then a gap filled over RPC, give the index that
/// RPC alone gives.
#[test]
fn the_index_is_the_same_as_over_rpc() {
    let dir = tempfile::tempdir().unwrap();
    let rpc = Rpc::new(9);
    let service = Service::start(dir.path(), rpc.clone(), rpc);
    service.reaches(8);
    let over_rpc = answers(&service.store, 8);
    service.finish(8);

    let dir = tempfile::tempdir().unwrap();
    let listener = listen(dir.path());
    let rpc = Rpc::new(5);
    let service = Service::start(dir.path(), rpc.clone(), rpc.clone());
    let mut client = Client::accept(&listener, 5);
    for height in [5, 6] {
        client.send(block(height));
        service.reaches(height);
    }
    let fetched = service.rpc.fetched.lock().unwrap().clone();
    assert_eq!(fetched.iter().max(), Some(&4), "RPC gave a streamed block");
    drop(client);
    rpc.grow(9);
    service.reaches(8);
    assert_eq!(answers(&service.store, 8), over_rpc);
    service.finish(8);
}

/// Leaves an index whose block 5 came from the stream and was never compared.
/// RPC has added more than `MAX_UNCONFIRMED` blocks above it since.
fn unconfirmed_index(dir: &Path, fifth: BlockRecord) {
    let listener = listen(dir);
    let rpc = Rpc::new(5);
    // The node that should confirm the blocks stays behind.
    let service = Service::start(dir, rpc.clone(), Rpc::new(5));
    let mut client = Client::accept(&listener, 5);
    client.send(fifth);
    service.reaches(5);
    drop((client, listener));
    std::fs::remove_file(dir.join("socket")).unwrap();
    rpc.grow(200);
    service.reaches(199);
    assert_eq!(service.store.unconfirmed().unwrap(), Some(5));
    service.stop.store(true, Relaxed);
    service.ended.join().unwrap().unwrap();
}

#[test]
fn a_restart_confirms_every_waiting_block() {
    for stream in [true, false] {
        let dir = tempfile::tempdir().unwrap();
        unconfirmed_index(dir.path(), block(5));
        let rpc = Rpc::new(200);
        let service =
            Service::start_with(dir.path(), rpc.clone(), vec![rpc], stream);
        service.confirms_all();
        service.finish(199);
    }
}

/// The index is refused until it is deleted, however often the service starts
/// and with or without the stream.
#[test]
fn a_wrong_block_is_found_again_after_every_restart() {
    let dir = tempfile::tempdir().unwrap();
    let mut wrong = block(5);
    wrong.txs[0].log = "changed".into();
    unconfirmed_index(dir.path(), wrong);
    for stream in [true, false, true] {
        let rpc = Rpc::new(230);
        let service =
            Service::start_with(dir.path(), rpc.clone(), vec![rpc], stream);
        let store = service.store.clone();
        let failed = service.fails();
        assert!(matches!(failed, Error::Conflict(5)), "{failed:?}");
        assert_eq!(store.unconfirmed().unwrap(), Some(5));
    }
}

#[test]
fn a_block_that_no_node_has_any_more_is_not_confirmed() {
    let dir = tempfile::tempdir().unwrap();
    unconfirmed_index(dir.path(), block(5));
    let pruned = Rpc {
        lowest: 50,
        ..Rpc::new(200)
    };
    let service = Service::start(dir.path(), Rpc::new(200), pruned.clone());
    let store = service.store.clone();
    let failed = service.fails().to_string();
    assert!(
        failed.contains("block 5 ") && failed.contains("--archive"),
        "{failed}"
    );
    assert_eq!(store.unconfirmed().unwrap(), Some(5));
    drop(store);
    // The archive has it.
    let sources = vec![pruned, Rpc::new(200)];
    let service = Service::start_with(dir.path(), Rpc::new(200), sources, true);
    service.confirms_all();
    service.finish(199);
}
