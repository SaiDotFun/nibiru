//! The command line of CosmoGuard, with the flags of the Go version.

use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::ExitCode;

use nibiru_node_guard::app::{App, COMMIT, VERSION};
use nibiru_node_guard::config::Config;
use tokio::signal::unix::{signal, SignalKind};
use tracing_subscriber::EnvFilter;

const USAGE: &str = "Usage:
  cosmoguard [flags]                    start the proxy
  cosmoguard validate [flags] [path]    check a config file
  cosmoguard version                    print the version

Flags:
  -config FILE        config file (default ~/cosmoguard.yaml)
  -log-level LEVEL    debug, info, warn or error (default info)
  -log-format FORMAT  json or text (default json)
  -version            print the version
";

struct Args {
    command: String,
    config: PathBuf,
    level: String,
    json: bool,
}

fn parse(args: impl Iterator<Item = String>) -> Result<Args, String> {
    let home = std::env::var_os("HOME").unwrap_or_default();
    let mut parsed = Args {
        command: "run".into(),
        config: Path::new(&home).join("cosmoguard.yaml"),
        level: "info".into(),
        json: true,
    };
    let mut args = args.peekable();
    if let Some(command) = args.next_if(|a| !a.starts_with('-')) {
        parsed.command = command;
    }
    while let Some(arg) = args.next() {
        let Some(flag) = arg.strip_prefix('-') else {
            parsed.config = arg.into();
            continue;
        };
        let flag = flag.strip_prefix('-').unwrap_or(flag);
        let (name, value) = match flag.split_once('=') {
            Some((name, value)) => (name, Some(value.to_string())),
            None => (flag, None),
        };
        match name {
            "version" => parsed.command = name.into(),
            "h" | "help" => parsed.command = "help".into(),
            "config" | "log-level" | "log-format" => {
                let value = value.or_else(|| args.next());
                let value = value
                    .ok_or_else(|| format!("flag needs a value: -{name}"))?;
                match name {
                    "config" => parsed.config = value.into(),
                    "log-level" => parsed.level = value.to_lowercase(),
                    _ => parsed.json = value != "text",
                }
            }
            _ => return Err(format!("unknown flag: {arg}")),
        }
    }
    Ok(parsed)
}

fn log(level: &str, json: bool) {
    let level = match level {
        "warning" => "warn",
        level @ ("debug" | "warn" | "error") => level,
        _ => "info",
    };
    let log = tracing_subscriber::fmt()
        .with_env_filter(EnvFilter::new(level))
        .with_target(false)
        .with_writer(std::io::stderr);
    match json {
        true => log.json().flatten_event(true).init(),
        false => log.with_ansi(false).init(),
    }
}

fn main() -> ExitCode {
    let args = match parse(std::env::args().skip(1)) {
        Ok(args) => args,
        Err(error) => {
            eprint!("{error}\n{USAGE}");
            return ExitCode::from(2);
        }
    };
    let result = match args.command.as_str() {
        "run" => run(args),
        "help" => {
            eprint!("{USAGE}");
            Ok(())
        }
        "version" => {
            // The reader may be gone.
            let _ = writeln!(
                std::io::stdout(),
                "Version: {VERSION}\nCommit hash: {COMMIT}"
            );
            Ok(())
        }
        "validate" => match Config::read(&args.config).and_then(App::check) {
            Ok(()) => {
                println!("config OK");
                Ok(())
            }
            Err(error) => Err(format!("config invalid: {error}")),
        },
        other => Err(format!("unknown command: {other}\n{USAGE}")),
    };
    match result {
        Ok(()) => ExitCode::SUCCESS,
        Err(error) => {
            eprintln!("{error}");
            ExitCode::FAILURE
        }
    }
}

#[tokio::main]
async fn run(args: Args) -> Result<(), String> {
    log(&args.level, args.json);
    let app = Config::read(&args.config).and_then(App::new);
    let app = app.map_err(|e| format!("cosmoguard startup failed: {e}"))?;
    let on = |kind| signal(kind).map_err(|e| e.to_string());
    let mut terminate = on(SignalKind::terminate())?;
    let mut interrupt = on(SignalKind::interrupt())?;
    let stop = async move {
        tokio::select! {
            _ = terminate.recv() => {}
            _ = interrupt.recv() => {}
        }
    };
    app.run(args.config, Config::read, stop)
        .await
        .map_err(|e| format!("cosmoguard failed: {e}"))
}
