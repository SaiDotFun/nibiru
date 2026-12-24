use std::collections::HashMap;
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft::BoxError;
use nibiru_bft_p2p::{ChannelDescriptor, Peer, PeerEvent};
use nibiru_bft_types::proto;
use nibiru_bft_types::proto::mempool::{message::Sum, Message, Txs};
use nibiru_bft_types::Bytes;
use prost::Message as _;
use tokio::sync::{mpsc, OwnedSemaphorePermit, Semaphore};
use tokio::time::sleep;

use crate::{Config, Pool, Rejected};

const CHANNEL: u8 = 0x30;
/// Memory for the messages of one peer that wait for `CheckTx`. While a block is
/// applied, none is checked. A peer that needs more loses only its own.
const ROOM: usize = 4 << 20;
/// How long to wait for a peer that is behind, or did not take a message.
const PAUSE: Duration = Duration::from_millis(100);

/// Register this with the switch to get the events for [`gossip`].
pub fn channel(config: &Config) -> ChannelDescriptor {
    ChannelDescriptor {
        id: CHANNEL,
        priority: 5,
        send_queue: 1,
        max_message: max_message(config),
    }
}

/// The size of a message with the largest transaction.
fn max_message(config: &Config) -> usize {
    let field = |len: usize| 1 + prost::length_delimiter_len(len) + len;
    field(field(config.max_tx_bytes))
}

/// Exchanges transactions with peers. Returns when `events` closes. Fails if the
/// application does, whoever gave the transaction to the pool, and then the
/// node must stop.
pub async fn gossip(
    mut events: mpsc::Receiver<PeerEvent>,
    pool: Arc<Pool>,
) -> Result<(), BoxError> {
    // Bounded by the room of each connection.
    let (batches, queue) = mpsc::unbounded_channel();
    let checking = pool.clone();
    let mut checks =
        tokio::task::spawn_blocking(move || check_all(&checking, queue));
    let largest = memory(max_message(pool.config()), 1);
    let limit = |peers: usize| {
        let peers = peers.min(Semaphore::MAX_PERMITS);
        (peers > 0).then(|| Arc::new(Semaphore::new(peers)))
    };
    let persistent = limit(pool.config().max_gossip_persistent);
    let others = limit(pool.config().max_gossip_others);
    let mut connections = HashMap::new();
    let mut last = 0;

    let ended = loop {
        let event = tokio::select! {
            event = events.recv() => event,
            err = pool.app_error() => {
                break Err(format!("application: {err}").into());
            }
            // Only a failure ends it before `batches` is gone.
            done = &mut checks => return done?,
        };
        let Some(event) = event else { break Ok(()) };
        match event {
            PeerEvent::Up(peer) => {
                last += 1;
                let room = Arc::new(Semaphore::new(ROOM.max(largest)));
                connections.insert(peer.id(), Connection { number: last, room });
                if pool.config().broadcast {
                    let turns = if peer.is_unconditional() {
                        None
                    } else if peer.is_persistent() {
                        persistent.clone()
                    } else {
                        others.clone()
                    };
                    tokio::spawn(send_all(pool.clone(), peer, last, turns));
                }
            }
            PeerEvent::Down { peer, .. } => {
                if let Some(connection) = connections.remove(&peer.id()) {
                    pool.forget(connection.number);
                }
            }
            PeerEvent::Message { peer, bytes, .. } => {
                let Some(connection) = connections.get(&peer.id()) else {
                    continue;
                };
                let size = bytes.len();
                let txs = match decode(&bytes, pool.config()) {
                    Ok(txs) => txs,
                    Err(err) => {
                        peer.stop_for_error(err);
                        continue;
                    }
                };
                let size = memory(size, txs.len()) as u32;
                // Waiting here would also hold up the peer's votes.
                match connection.room.clone().try_acquire_many_owned(size) {
                    Ok(room) => {
                        let from = connection.number;
                        // Fails only if the checks failed, which the loop sees
                        // next.
                        let _ = batches.send(Batch {
                            from,
                            txs,
                            _room: room,
                        });
                    }
                    Err(_) => {
                        let peer = peer.id();
                        tracing::debug!(%peer, "too many unchecked txs, dropped some");
                    }
                }
            }
        }
    };
    drop(batches);
    checks.await??;
    ended
}

/// What a decoded message of `size` bytes holds while it waits.
fn memory(size: usize, txs: usize) -> usize {
    size + size_of::<Batch>() + txs * size_of::<Bytes>()
}

struct Connection {
    /// Not the peer's ID: transactions that still wait when it is gone must not
    /// count as sent by its next connection.
    number: u64,
    room: Arc<Semaphore>,
}

struct Batch {
    from: u64,
    txs: Vec<Bytes>,
    _room: OwnedSemaphorePermit,
}

/// One at a time, because a sender's transactions must stay in order. Fails if
/// the application does, which is not how it refuses a transaction.
fn check_all(
    pool: &Pool,
    mut queue: mpsc::UnboundedReceiver<Batch>,
) -> Result<(), BoxError> {
    while let Some(Batch { from, txs, _room }) = queue.blocking_recv() {
        for tx in txs {
            // The node stops, so the rest does not matter.
            if queue.is_closed() {
                return Ok(());
            }
            match pool.check_tx(tx, Some(from)) {
                Ok(_) | Err(Rejected::Seen | Rejected::Full { .. }) => {}
                Err(err @ Rejected::App(_)) => return Err(err.into()),
                Err(err) => {
                    tracing::info!(connection = from, %err, "refused a transaction")
                }
            }
        }
    }
    Ok(())
}

/// Sends the pool to one peer in order, and then each new transaction.
///
/// With a limit on peers it first waits for its turn, which lasts until the peer
/// is gone.
async fn send_all(
    pool: Arc<Pool>,
    peer: Arc<Peer>,
    connection: u64,
    turns: Option<Arc<Semaphore>>,
) {
    let mut newest = pool.subscribe();
    let mut last = 0;
    let work = async {
        let _turn = match &turns {
            Some(turns) => Some(turns.acquire().await),
            None => None,
        };
        loop {
            // Before the look at the pool, so that no change is missed.
            newest.borrow_and_update();
            let Some(next) = pool.after(last, connection) else {
                if newest.changed().await.is_err() {
                    return;
                }
                continue;
            };
            // One block behind is close enough to check it.
            if peer.height() < next.height - 1 {
                sleep(PAUSE).await;
                continue;
            }
            if !next.peer_has_it && !peer.send(CHANNEL, encode(next.tx)).await {
                sleep(PAUSE).await;
                continue;
            }
            last = next.number;
        }
    };
    tokio::select! {
        _ = work => {}
        _ = peer.closed() => {}
    }
}

/// Go sends one transaction in each message, and so do we.
pub(crate) fn encode(tx: Bytes) -> Bytes {
    let txs = Txs { txs: vec![tx] };
    let message = Message {
        sum: Some(Sum::Txs(txs)),
    };
    message.encode_to_vec().into()
}

/// The transactions of a message. An error means that the peer broke a rule.
///
/// If the list comes again, only the last one counts, but as in Go the rules
/// hold for all of them together.
fn decode(mut bytes: &[u8], config: &Config) -> Result<Vec<Bytes>, BoxError> {
    let max = config.max_tx_bytes;
    let (mut last, mut count, mut size) = (Vec::new(), 0, 0);
    while !bytes.is_empty() {
        let field = bytes;
        proto::skip(&mut bytes)?;
        let field = &field[..field.len() - bytes.len()];
        let Some(Sum::Txs(Txs { txs })) = proto::decode::<Message>(field)?.sum
        else {
            continue;
        };
        if txs.iter().any(|tx| tx.is_empty()) {
            return Err("empty transaction".into());
        }
        count += txs.len();
        size += txs.iter().map(|tx| tx.len()).sum::<usize>();
        if size > max {
            return Err(format!("transactions of more than {max} bytes").into());
        }
        last = txs;
    }
    if count == 0 {
        return Err("mempool message without transactions".into());
    }
    Ok(last)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Go's `TestMempoolVectors`.
    #[test]
    fn encodes_like_go() {
        for (tx, want) in [
            (&[123][..], "0a030a017b"),
            (
                b"proto encoding in mempool",
                "0a1b0a1970726f746f20656e636f64696e6720696e206d656d706f6f6c",
            ),
        ] {
            let encoded = encode(Bytes::copy_from_slice(tx));
            assert_eq!(hex::encode(&encoded), want);
            assert_eq!(decode(&encoded, &Config::default()).unwrap(), [tx]);
        }
    }

    /// The cases of Go's `TestFilterMempoolMsgBytes`.
    #[test]
    fn refuses_bad_batches() {
        let config = Config {
            max_tx_bytes: 1024,
            ..Config::default()
        };
        let ok = |txs: Vec<Vec<u8>>| {
            let txs = txs.into_iter().map(Bytes::from).collect();
            let sum = Some(Sum::Txs(Txs { txs }));
            decode(&Message { sum }.encode_to_vec(), &config).is_ok()
        };
        assert!(ok(vec![b"one".to_vec(), b"two".to_vec()]));
        assert!(ok(vec![vec![0; 1024]]));
        assert!(!ok(vec![]));
        assert!(!ok(vec![vec![]]));
        assert!(!ok(vec![vec![]; 10_000]));
        assert!(!ok(vec![vec![0; 1025]]));
        assert!(!ok(vec![vec![1]; 1025]));
        assert!(decode(&[], &config).is_err());
        assert!(decode(&[0xff; 16], &config).is_err());
    }

    /// As in Go, the last field counts, and the rules hold for both.
    #[test]
    fn reads_a_repeated_field_like_go() {
        let config = Config {
            max_tx_bytes: 1024,
            ..Config::default()
        };
        let both = |first: Vec<u8>, second: Vec<u8>| {
            let message = [encode(first.into()), encode(second.into())];
            decode(&message.concat(), &config)
        };
        assert_eq!(both(vec![1], vec![2]).unwrap(), [vec![2]]);
        assert!(both(vec![], vec![2]).is_err());
        // The key of the list, with a bit that Go drops.
        let longer = hex::decode("8a808080800103").unwrap();
        let longer = [&longer[..], b"\x0a\x01\x07"].concat();
        assert_eq!(decode(&longer, &config).unwrap(), [vec![7]]);
        assert!(both(vec![1; 600], vec![2; 600]).is_err());
    }

    /// See `bft-proto/testdata/messages` for the format.
    #[test]
    fn accepts_the_messages_that_go_accepts() {
        let lines = include_str!("../../bft-proto/testdata/messages.txt");
        let (mut accepted, mut refused) = (0, 0);
        for line in lines.lines() {
            let mut fields = line.splitn(4, ' ');
            let mut field = || fields.next().unwrap();
            let (reactor, outcome) = (field(), field());
            let (bytes, change) = (hex::decode(field()).unwrap(), field());
            if reactor != "mempool" {
                continue;
            }
            let ours = decode(&bytes, &Config::default()).is_ok();
            assert_eq!(ours, outcome == "accept", "{change}");
            *(if ours { &mut accepted } else { &mut refused }) += 1;
        }
        assert!(accepted > 5 && refused > 5, "{accepted}, {refused}");
    }

    #[test]
    fn the_largest_transaction_fits_the_channel() {
        for max_tx_bytes in [1, 125, 126, 127, 128, 16_384, 1 << 20] {
            let config = Config {
                max_tx_bytes,
                ..Config::default()
            };
            let encoded = encode(vec![0; max_tx_bytes].into());
            assert_eq!(encoded.len(), channel(&config).max_message);
        }
    }
}
