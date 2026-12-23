//! Serves the Ethereum JSON-RPC in front of a Go node.

use std::error::Error;
use std::sync::Arc;

use nibiru_node_eth_rpc::{serve, EthApi, Limits, ServerLimits};
use nibiru_node_rpc::GoNode;
use tokio::signal::unix::{signal, SignalKind};

const USAGE: &str = "\
usage: nibiru-eth-rpc BFT_RPC_URL LISTEN_ADDRESS [NAMESPACES]
example: nibiru-eth-rpc http://127.0.0.1:26657 127.0.0.1:8545 eth,net,web3,debug";

#[tokio::main]
async fn main() -> Result<(), Box<dyn Error>> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let (url, listen, namespaces) = match args.as_slice() {
        [url, listen] => (url, listen, None),
        [url, listen, names] => (url, listen, Some(names)),
        _ => return Err(USAGE.into()),
    };
    let mut limits = Limits::default();
    if let Some(names) = namespaces {
        limits.namespaces = names.split(',').map(String::from).collect();
    }
    let url = url.clone();
    let connect = move || GoNode::connect(&url);
    let node = Arc::new(tokio::task::spawn_blocking(connect).await??);
    let api = EthApi::new(node, limits).await.map_err(|e| e.message)?;
    let listener = tokio::net::TcpListener::bind(listen).await?;
    println!("listening on {}", listener.local_addr()?);
    let mut terminate = signal(SignalKind::terminate())?;
    let stop = async {
        tokio::select! {
            _ = tokio::signal::ctrl_c() => {}
            _ = terminate.recv() => {}
        }
    };
    serve(vec![listener], Arc::new(api), ServerLimits::default(), stop).await;
    Ok(())
}
