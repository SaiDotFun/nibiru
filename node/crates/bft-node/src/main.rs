//! `nibiru-bft-node [--validator] HOME` runs a node home that Go's `init` made,
//! on the application at `proxy_app`. Without the flag it only follows the chain.
//!
//! `nibiru-bft-node --compact HOME` shrinks the block database of a stopped node.

use std::future::Future;
use std::io::{stderr, ErrorKind, IsTerminal};
use std::path::PathBuf;
use std::process::ExitCode;
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft_node::{compact, Config, Node, Result, Role};
use nibiru_bft_state::SocketClient;
use tokio::signal::unix::{signal, SignalKind};

/// How long to wait before looking for the application again.
const RETRY: Duration = Duration::from_secs(3);

#[tokio::main]
async fn main() -> ExitCode {
    let log = tracing_subscriber::fmt().with_writer(stderr);
    if stderr().is_terminal() {
        log.init();
    } else {
        // No color codes in a log file or a service manager's journal.
        log.with_ansi(false).init();
    }
    match run().await {
        Ok(()) => ExitCode::SUCCESS,
        Err(err) => {
            // A returned error would be printed with quotes and escapes.
            eprintln!("Error: {err}");
            ExitCode::FAILURE
        }
    }
}

async fn run() -> Result<()> {
    let args: Vec<_> = std::env::args_os().skip(1).collect();
    let (role, home) = match &args[..] {
        [home] => (Role::Follower, home),
        [flag, home] if flag == "--validator" => (Role::Validator, home),
        [flag, home] if flag == "--compact" => {
            let (before, after) = compact(&Config::load(&PathBuf::from(home))?)?;
            println!("block database: {before} bytes before, {after} now");
            return Ok(());
        }
        _ => {
            return Err(
                "usage: nibiru-bft-node [--validator | --compact] HOME".into()
            )
        }
    };
    let config = Config::load(&PathBuf::from(home))?;
    let app = Arc::new(connect(&config.base.proxy_app, RETRY).await?);
    let mut node = Node::start(&config, app, role).await?;
    tokio::select! {
        ended = node.wait() => ended,
        () = stop_request()? => {
            let again = stop_request()?;
            tokio::select! {
                ended = node.stop() => ended,
                () = again => {
                    // A return would wait for the application too.
                    eprintln!("stopped again, so not waiting for the block");
                    std::process::exit(1)
                }
            }
        }
    }
}

/// Waits for an application that does not listen yet.
async fn connect(addr: &str, retry: Duration) -> Result<SocketClient> {
    loop {
        match SocketClient::connect(addr) {
            Ok(app) => return Ok(app),
            Err(err) if err.kind() == ErrorKind::InvalidInput => {
                return Err(format!("proxy_app {addr:?}: {err}").into());
            }
            Err(err) => tracing::warn!(addr, %err, "no application yet"),
        }
        tokio::time::sleep(retry).await;
    }
}

/// Ends when the user presses Ctrl-C or a service manager sends SIGTERM. From
/// the call on, neither signal kills the process.
fn stop_request() -> Result<impl Future<Output = ()>> {
    let mut interrupt = signal(SignalKind::interrupt())?;
    let mut terminate = signal(SignalKind::terminate())?;
    Ok(async move {
        tokio::select! {
            _ = interrupt.recv() => {}
            _ = terminate.recv() => {}
        }
    })
}

#[cfg(test)]
mod tests {
    use std::os::unix::net::UnixListener;
    use std::process::Command;

    use super::*;

    #[tokio::test]
    async fn waits_for_the_application() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("app.sock");
        let addr = format!("unix://{}", path.display());
        let app = tokio::spawn(async move {
            connect(&addr, Duration::from_millis(10)).await
        });
        tokio::time::sleep(Duration::from_millis(100)).await;
        assert!(!app.is_finished());
        let _listener = UnixListener::bind(path).unwrap();
        let app = tokio::time::timeout(Duration::from_secs(10), app);
        app.await.expect("connects").unwrap().unwrap();
        // More tries would not help here.
        assert!(connect("http://localhost", RETRY).await.is_err());
    }

    #[tokio::test]
    async fn both_signals_ask_for_a_stop() {
        for name in ["INT", "TERM"] {
            let request = stop_request().unwrap();
            let sent = Command::new("kill")
                .args(["-s", name, &std::process::id().to_string()])
                .status()
                .unwrap();
            assert!(sent.success());
            tokio::time::timeout(Duration::from_secs(10), request)
                .await
                .expect(name);
        }
    }
}
