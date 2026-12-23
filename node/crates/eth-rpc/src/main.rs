//! Serves the Ethereum JSON-RPC in front of a Go node.

use std::error::Error;
use std::sync::Arc;

use nibiru_node_eth_rpc::{router, EthApi, Limits, ServerLimits};
use nibiru_node_rpc::GoNode;

const USAGE: &str = "usage: nibiru-eth-rpc BFT_RPC_URL LISTEN_ADDRESS\n\
    example: nibiru-eth-rpc http://127.0.0.1:26657 127.0.0.1:8545";

#[tokio::main]
async fn main() -> Result<(), Box<dyn Error>> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let [url, listen] = args.as_slice() else {
        return Err(USAGE.into());
    };
    let url = url.clone();
    let connect = move || GoNode::connect(&url);
    let node = Arc::new(tokio::task::spawn_blocking(connect).await??);
    let api = EthApi::new(node, Limits::default())
        .await
        .map_err(|e| e.message)?;
    let listener = tokio::net::TcpListener::bind(listen).await?;
    println!("listening on {}", listener.local_addr()?);
    axum::serve(listener, router(Arc::new(api), ServerLimits::default()))
        .with_graceful_shutdown(async {
            let _ = tokio::signal::ctrl_c().await;
        })
        .await?;
    Ok(())
}
