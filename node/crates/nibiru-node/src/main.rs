//! Serves the application to a consensus engine over ABCI:
//!
//!     nibiru-node unix:///tmp/nibiru.sock ~/.nibiru-node
// shortcut: consensus runs in another process. Once the Rust engine is a
// library, this binary runs it in process with the same application.

use std::path::Path;
use std::sync::Arc;

use nibiru_node::NodeApp;
use nibiru_node_abci::Server;

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let [address, dir] = &args[..] else {
        return Err("usage: nibiru-node ADDRESS DIRECTORY".into());
    };
    let app = NodeApp::open(Path::new(dir), vec![])?;
    let server = Server::bind(address)?;
    println!("listening on {address}");
    server.serve(Arc::new(app))
}
