//! `nibiru-bft-node [--validator] HOME` runs a node home that Go's `init` made,
//! on the application at `proxy_app`. Without the flag it only follows the chain.

use std::path::PathBuf;
use std::sync::Arc;

use nibiru_bft_node::{Config, Node, Result, Role};
use nibiru_bft_state::SocketClient;

#[tokio::main]
async fn main() -> Result<()> {
    tracing_subscriber::fmt()
        .with_writer(std::io::stderr)
        .init();
    let args: Vec<_> = std::env::args_os().skip(1).collect();
    let (role, home) = match &args[..] {
        [home] => (Role::Follower, home),
        [flag, home] if flag == "--validator" => (Role::Validator, home),
        _ => return Err("usage: nibiru-bft-node [--validator] HOME".into()),
    };
    let config = Config::load(&PathBuf::from(home))?;
    let app = Arc::new(SocketClient::connect(&config.base.proxy_app)?);
    let mut node = Node::start(&config, app, role).await?;
    tokio::select! {
        ended = node.wait() => ended,
        signal = tokio::signal::ctrl_c() => {
            signal?;
            node.stop().await
        }
    }
}
