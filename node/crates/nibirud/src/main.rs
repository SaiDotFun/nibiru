//! `nibirud HOME` runs the node of a home directory with
//! `config/genesis.json` and `config/priv_validator_key.json`, until Ctrl-C or
//! SIGTERM. `config/config.toml` and `config/app.toml` are optional.

use std::path::Path;

use nibirud::{Node, Result};
use tokio::signal::unix::{signal, SignalKind};

#[tokio::main]
async fn main() -> Result<()> {
    let args: Vec<_> = std::env::args_os().skip(1).collect();
    let [home] = &args[..] else {
        return Err("usage: nibirud HOME".into());
    };
    // From here on, neither signal kills the process.
    let mut interrupt = signal(SignalKind::interrupt())?;
    let mut terminate = signal(SignalKind::terminate())?;
    let mut signalled = async || {
        tokio::select! {
            _ = interrupt.recv() => {}
            _ = terminate.recv() => {}
        }
    };

    let node = Node::start(Path::new(home)).await?;
    let addresses = &node.addresses;
    println!("started at height {}", node.height);
    println!("rpc {}", addresses.rpc);
    println!("grpc {}", addresses.grpc);
    println!("rest {}", addresses.rest);
    for address in &addresses.ethereum {
        println!("ethereum {address}");
    }

    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let running = node.run(async { drop(stopped.await) });
    tokio::pin!(running);
    let height = tokio::select! {
        ended = &mut running => ended?,
        () = signalled() => {
            drop(stop);
            tokio::select! {
                ended = &mut running => ended?,
                () = signalled() => {
                    eprintln!("stopped again, so not waiting for the node");
                    std::process::exit(1)
                }
            }
        }
    };
    println!("stopped at height {height}");
    Ok(())
}
