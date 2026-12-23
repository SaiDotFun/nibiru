//! ABCI 2.0 for the Rust node: the message types from `bft/`, the
//! [`Application`] trait, the socket server that consensus connects to, and
//! [`SnapshotAdapter`] for state sync.

mod app;
mod server;
mod snapshots;

pub use app::{fit_txs, Application};
pub use nibiru_bft_proto::{abci, crypto, types, version};
pub use server::Server;
pub use snapshots::SnapshotAdapter;

#[cfg(test)]
mod tests {
    use super::abci::{Request, Response};
    use prost::Message;

    /// Go wrote these with every field set (`TestMessageVectors`). `prost`
    /// drops fields it does not know, so equal bytes mean that no field is
    /// missing or has another type.
    #[test]
    fn every_field_survives_a_round_trip() {
        let vectors = include_str!("../testdata/messages.hex");
        assert_eq!(vectors.lines().count(), 16 + 17);
        for line in vectors.lines() {
            let mut parts = line.split(' ');
            let (kind, name) = (parts.next().unwrap(), parts.next().unwrap());
            let hex = parts.next().unwrap();
            let bytes: Vec<u8> = (0..hex.len())
                .step_by(2)
                .map(|i| u8::from_str_radix(&hex[i..i + 2], 16).unwrap())
                .collect();
            let again = match kind {
                "request" => {
                    Request::decode(&bytes[..]).unwrap().encode_to_vec()
                }
                _ => Response::decode(&bytes[..]).unwrap().encode_to_vec(),
            };
            assert_eq!(again, bytes, "{name}");
        }
    }
}
