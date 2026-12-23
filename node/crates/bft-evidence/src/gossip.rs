use std::collections::HashSet;
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft_p2p::{ChannelDescriptor, Peer, PeerEvent};
use nibiru_bft_state::Error;
use nibiru_bft_types::proto::{self, types as pb, Message};
use nibiru_bft_types::{Bytes, Evidence, EvidenceParams};
use tokio::sync::mpsc;
use tokio::task::{spawn_blocking, JoinSet};
use tokio::time::sleep;

use crate::pool::Key;
use crate::Pool;

const MAX_MESSAGE: usize = 1 << 20;
/// Register this with the switch to get the events for [`gossip`].
pub const CHANNEL: ChannelDescriptor = ChannelDescriptor {
    id: 0x38,
    priority: 6,
    send_queue: 1,
    max_message: MAX_MESSAGE,
};
/// How soon to look again at evidence that a peer could not check yet.
const RETRY: Duration = Duration::from_secs(1);

/// Sends pending evidence to each peer once per connection, and adds what
/// peers send. Returns when `events` closes. Needs the peers' heights, which
/// the consensus reactor sets.
pub async fn gossip(mut events: mpsc::Receiver<PeerEvent>, pool: Arc<Pool>) {
    let mut senders = JoinSet::new();
    while let Some(event) = events.recv().await {
        match event {
            PeerEvent::Up(peer) => {
                senders.spawn(send_all(peer, pool.clone()));
            }
            PeerEvent::Message { peer, bytes, .. } => {
                // One message at a time, so that peers wait and not we.
                let pool = pool.clone();
                let received =
                    spawn_blocking(move || receive(&pool, bytes)).await;
                match received {
                    Ok(Ok(())) => {}
                    Ok(Err(err @ (Error::Invalid(_) | Error::Types(_)))) => {
                        tracing::warn!(peer = %peer.id(), %err, "bad evidence");
                        peer.stop_for_error(err);
                    }
                    Ok(Err(err)) => {
                        tracing::error!(%err, "could not add evidence")
                    }
                    Err(err) => tracing::error!(%err, "adding evidence failed"),
                }
            }
            PeerEvent::Down { .. } => while senders.try_join_next().is_some() {},
        }
    }
}

fn receive(pool: &Pool, bytes: Bytes) -> Result<(), Error> {
    for ev in decode(bytes)? {
        pool.add(ev)?;
    }
    Ok(())
}

/// Checks the whole list before any of it is used, as Go does.
fn decode(bytes: Bytes) -> Result<Vec<Evidence>, Error> {
    let list = proto::decode::<pb::EvidenceList>(bytes)
        .map_err(|e| Error::Invalid(e.to_string()))?;
    let mut evidence = Vec::with_capacity(list.evidence.len());
    for ev in list.evidence {
        evidence.push(Evidence::try_from(ev)?);
    }
    Ok(evidence)
}

async fn send_all(peer: Arc<Peer>, pool: Arc<Pool>) {
    tokio::select! {
        () = peer.closed() => {}
        () = send_new(&peer, &pool) => {}
    }
}

async fn send_new(peer: &Peer, pool: &Arc<Pool>) {
    let mut sent: HashSet<Key> = HashSet::new();
    let mut added = pool.watch();
    loop {
        added.mark_unchanged();
        let from = pool.clone();
        let Ok((pending, params)) =
            spawn_blocking(move || from.to_gossip()).await
        else {
            return;
        };
        sent.retain(|key| pending.contains_key(key));
        let mut waiting = false;
        for (key, ev) in pending {
            if sent.contains(&key) {
                continue;
            }
            match can_check(peer.height(), &ev, &params) {
                Some(true) => {}
                Some(false) => continue,
                None => {
                    waiting = true;
                    continue;
                }
            }
            let list = pb::EvidenceList {
                evidence: vec![(&*ev).into()],
            };
            let bytes = list.encode_to_vec();
            // The peer would disconnect us for a longer message.
            if bytes.len() > MAX_MESSAGE
                || peer.send(CHANNEL.id, bytes.into()).await
            {
                sent.insert(key);
            } else {
                waiting = true;
            }
        }
        if waiting {
            sleep(RETRY).await;
        } else if added.changed().await.is_err() {
            return;
        }
    }
}

/// Whether a peer that works on `height` can check this evidence. `None`
/// means not yet: it lacks a block, or the commit of the conflicting block's
/// height, which comes with the block after. `false` means that it is too old
/// there.
fn can_check(
    height: i64,
    ev: &Evidence,
    params: &EvidenceParams,
) -> Option<bool> {
    let needs = match ev {
        Evidence::DuplicateVote(_) => ev.height(),
        Evidence::LightClientAttack(attack) => {
            attack.conflicting_block.signed_header.header.height + 1
        }
    };
    if height <= needs {
        return None;
    }
    Some(height - ev.height() <= params.max_age_num_blocks)
}

#[cfg(test)]
#[path = "gossip_test.rs"]
mod tests;
