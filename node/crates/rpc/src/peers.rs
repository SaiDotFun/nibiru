//! The peers in `net_info`, with Go's names.

use std::time::{Duration, SystemTime, UNIX_EPOCH};

use nibiru_bft_p2p::conn::{ChannelStatus, ConnStatus};
use nibiru_bft_p2p::{FlowStatus, Switch};
use nibiru_bft_types::proto::p2p::DefaultNodeInfo;
use nibiru_bft_types::Time;
use serde::Serialize;

use crate::json::go;

#[derive(Serialize)]
pub struct Peer {
    #[serde(with = "go")]
    node_info: DefaultNodeInfo,
    is_outbound: bool,
    connection_status: Connection,
    remote_ip: String,
}

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Connection {
    #[serde(with = "go")]
    duration: i64,
    send_monitor: Flow,
    recv_monitor: Flow,
    channels: Vec<Channel>,
}

/// Go's fields for the end of a transfer have no value here, as in Go.
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Flow {
    #[serde(with = "go")]
    start: Time,
    #[serde(with = "go")]
    bytes: i64,
    #[serde(with = "go")]
    samples: i64,
    #[serde(with = "go")]
    inst_rate: i64,
    #[serde(with = "go")]
    cur_rate: i64,
    #[serde(with = "go")]
    avg_rate: i64,
    #[serde(with = "go")]
    peak_rate: i64,
    #[serde(with = "go")]
    bytes_rem: i64,
    #[serde(with = "go")]
    duration: i64,
    #[serde(with = "go")]
    idle: i64,
    #[serde(with = "go")]
    time_rem: i64,
    progress: u32,
    active: bool,
}

#[derive(Serialize)]
struct Channel {
    #[serde(rename = "ID")]
    id: u8,
    #[serde(rename = "SendQueueCapacity", with = "go")]
    capacity: i64,
    #[serde(rename = "SendQueueSize", with = "go")]
    size: i64,
    #[serde(rename = "Priority", with = "go")]
    priority: i64,
    #[serde(rename = "RecentlySent", with = "go")]
    recently_sent: i64,
}

pub fn list(switch: &Switch) -> Vec<Peer> {
    let peers = switch.peers();
    let peers = peers.iter().map(|peer| Peer {
        node_info: peer.info().to_proto(),
        is_outbound: peer.is_outbound(),
        connection_status: peer.status().into(),
        remote_ip: peer.address().ip.to_string(),
    });
    peers.collect()
}

fn nanos(duration: Duration) -> i64 {
    duration.as_nanos() as i64
}

impl From<ConnStatus> for Connection {
    fn from(status: ConnStatus) -> Self {
        Self {
            duration: nanos(status.send.duration),
            send_monitor: status.send.into(),
            recv_monitor: status.recv.into(),
            channels: status.channels.into_iter().map(Into::into).collect(),
        }
    }
}

impl From<FlowStatus> for Flow {
    fn from(flow: FlowStatus) -> Self {
        let now = SystemTime::now().duration_since(UNIX_EPOCH);
        let start = now.unwrap_or_default().saturating_sub(flow.duration);
        Self {
            start: Time::from_unix_nanos(nanos(start)),
            bytes: flow.bytes as i64,
            samples: flow.samples as i64,
            inst_rate: flow.instant_rate.round() as i64,
            cur_rate: flow.current_rate.round() as i64,
            avg_rate: flow.average_rate.round() as i64,
            peak_rate: flow.peak_rate.round() as i64,
            bytes_rem: 0,
            duration: nanos(flow.duration),
            idle: nanos(flow.idle),
            time_rem: 0,
            progress: 0,
            active: true,
        }
    }
}

impl From<ChannelStatus> for Channel {
    fn from(channel: ChannelStatus) -> Self {
        Self {
            id: channel.id,
            capacity: channel.queue_capacity as i64,
            size: channel.queue_size as i64,
            priority: channel.priority.into(),
            recently_sent: channel.recently_sent as i64,
        }
    }
}
