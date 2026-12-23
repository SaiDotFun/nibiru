//! `nibiru-bft-node HOME` follows the chain of a node home that Go's `init`
//! made, on the application at `proxy_app`.

use std::path::PathBuf;
use std::sync::Arc;

use nibiru_bft_node::{Config, Node, Result};
use nibiru_bft_state::SocketClient;

#[tokio::main]
async fn main() -> Result<()> {
    tracing_subscriber::fmt()
        .with_writer(std::io::stderr)
        .init();
    let mut args = std::env::args_os().skip(1);
    let (Some(home), None) = (args.next(), args.next()) else {
        return Err("usage: nibiru-bft-node HOME".into());
    };
    let config = Config::load(&PathBuf::from(home))?;
    let app = Arc::new(SocketClient::connect(&config.base.proxy_app)?);
    let mut node = Node::start(&config, app).await?;
    tokio::select! {
        ended = node.wait() => ended,
        signal = tokio::signal::ctrl_c() => {
            signal?;
            node.stop().await
        }
    }
}
