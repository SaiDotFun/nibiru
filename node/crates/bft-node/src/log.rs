//! `log_level` and `log_format` of `config.toml`.

use std::collections::BTreeMap;
use std::io::{stderr, IsTerminal};

use nibiru_bft_node::Result;
use tracing::Subscriber;
use tracing_subscriber::filter::{LevelFilter, Targets};
use tracing_subscriber::fmt::MakeWriter;
use tracing_subscriber::prelude::*;

/// Go's modules, and the code here that does the same work. Go's `crypto`,
/// `events`, `eventsearch`, `main`, `privval`, `proxy`, `pubsub`, `rpc`,
/// `rpc-server` and `txindex` have no clear counterpart.
const MODULES: [(&str, &[&str]); 9] = [
    ("blocksync", &["nibiru_bft_blocksync"]),
    ("consensus", &["nibiru_bft_consensus", "nibiru_bft_reactor"]),
    ("evidence", &["nibiru_bft_evidence"]),
    ("light", &["nibiru_bft_light"]),
    ("mempool", &["nibiru_bft_mempool"]),
    ("p2p", &["nibiru_bft_p2p"]),
    ("pex", &["nibiru_bft_pex"]),
    ("state", &["nibiru_bft_state"]),
    (
        "statesync",
        &["nibiru_bft_statesync", "nibiru_bft_node::statesync"],
    ),
];

/// Starts logging to standard error.
pub fn init(level: &str, format: &str) -> Result<()> {
    let (filter, unknown) = filter(level)?;
    // No color codes in a log file or a service manager's journal.
    let colors = stderr().is_terminal();
    subscriber(filter, format, colors, stderr)?.init();
    for module in unknown {
        tracing::warn!(module, "log_level has no effect for this module");
    }
    Ok(())
}

fn subscriber<W>(
    filter: Targets,
    format: &str,
    colors: bool,
    writer: W,
) -> Result<impl Subscriber + Send + Sync>
where
    W: for<'a> MakeWriter<'a> + Send + Sync + 'static,
{
    let layer = tracing_subscriber::fmt::layer()
        .with_ansi(colors)
        .with_writer(writer);
    let layer = match format {
        "plain" => layer.boxed(),
        "json" => layer.json().flatten_event(true).boxed(),
        _ => {
            let reason = "is neither \"plain\" nor \"json\"";
            return Err(format!("log_format {format:?} {reason}").into());
        }
    };
    Ok(tracing_subscriber::registry().with(layer.with_filter(filter)))
}

/// Reads one level for everything, such as `info`, or a list of modules, such
/// as `state:debug,*:error`. As in Go, `*` is every other module, at `info` if
/// it is not in the list. Also returns the modules that are not in [`MODULES`].
fn filter(setting: &str) -> Result<(Targets, Vec<String>)> {
    let list = match setting.contains(':') {
        true => setting.to_string(),
        false => format!("*:{setting}"),
    };
    let mut levels = BTreeMap::new();
    for pair in list.split(',') {
        let read = pair.split_once(':');
        let read = read.and_then(|(module, name)| Some((module, level(name)?)));
        let (module, level) = read.ok_or_else(|| {
            format!("log_level {setting:?}: {pair:?} is not a module and level")
        })?;
        levels.insert(module, level);
    }
    let default = levels.remove("*").unwrap_or(LevelFilter::INFO);
    let mut filter = Targets::new().with_default(default);
    for (module, targets) in MODULES {
        let level = levels.remove(module).unwrap_or(default);
        // Each one, because a target also stands for all that begin like it:
        // `nibiru_bft_state` for `nibiru_bft_statesync`.
        for target in targets {
            filter = filter.with_target(*target, level);
        }
    }
    Ok((filter, levels.into_keys().map(Into::into).collect()))
}

/// The names that the Go engine knows, and those that `nibid` does.
fn level(name: &str) -> Option<LevelFilter> {
    Some(match name {
        "trace" => LevelFilter::TRACE,
        "debug" => LevelFilter::DEBUG,
        "info" => LevelFilter::INFO,
        "warn" => LevelFilter::WARN,
        "error" => LevelFilter::ERROR,
        // This node logs nothing above an error.
        "fatal" | "panic" | "none" | "disabled" => LevelFilter::OFF,
        _ => return None,
    })
}

#[cfg(test)]
mod tests {
    use std::io::{Read, Seek};

    use tracing::Level;

    use super::*;

    #[test]
    fn sets_levels_for_modules() {
        let enabled = |setting, target, level| {
            filter(setting).unwrap().0.would_enable(target, &level)
        };
        let (state, sync) = ("nibiru_bft_state", "nibiru_bft_statesync");
        for (setting, target, most) in [
            ("info", state, Level::INFO),
            ("error", "nibiru_bft_node", Level::ERROR),
            ("state:debug", state, Level::DEBUG),
            // Without a default, it is info.
            ("state:debug", sync, Level::INFO),
            ("state:error", "nibiru_bft_node", Level::INFO),
            ("state:info,p2p:error,*:warn", state, Level::INFO),
            (
                "state:info,p2p:error,*:warn",
                "nibiru_bft_p2p",
                Level::ERROR,
            ),
            ("state:info,p2p:error,*:warn", sync, Level::WARN),
            (
                "consensus:trace",
                "nibiru_bft_reactor::driver",
                Level::TRACE,
            ),
            (
                "statesync:debug",
                "nibiru_bft_node::statesync",
                Level::DEBUG,
            ),
            // The last one counts.
            ("p2p:error,p2p:debug", "nibiru_bft_p2p", Level::DEBUG),
        ] {
            for level in [
                Level::ERROR,
                Level::WARN,
                Level::INFO,
                Level::DEBUG,
                Level::TRACE,
            ] {
                let expected = level <= most;
                let is = enabled(setting, target, level);
                assert_eq!(is, expected, "{setting} {target} {level}");
            }
        }
        for setting in ["none", "disabled", "state:none"] {
            assert!(!enabled(setting, state, Level::ERROR), "{setting}");
        }
    }

    #[test]
    fn names_modules_without_a_counterpart() {
        let (_, unknown) = filter("rpc:debug,state:info,*:error").unwrap();
        assert_eq!(unknown, ["rpc"]);
    }

    #[test]
    fn refuses_what_is_not_a_level() {
        for setting in [
            "",
            "verbose",
            "INFO",
            "info,debug",
            "state",
            "state:",
            "state:loud",
            "state:info,p2p",
            "state:info, p2p:error:x",
            "*:all",
        ] {
            let Err(err) = filter(setting) else {
                panic!("accepted {setting:?}");
            };
            assert!(err.to_string().contains("log_level"), "{err}");
        }
    }

    /// What one message looks like in `format`.
    fn written(format: &str) -> Result<String> {
        let mut file = tempfile::tempfile()?;
        let (filter, _) = filter("p2p:error")?;
        let log = subscriber(filter, format, false, file.try_clone()?)?;
        tracing::subscriber::with_default(log, || {
            tracing::info!(height = 7, "hello");
            tracing::info!(target: "nibiru_bft_p2p", "left out");
        });
        file.rewind()?;
        let mut text = String::new();
        file.read_to_string(&mut text)?;
        Ok(text)
    }

    #[test]
    fn writes_both_formats() {
        let plain = written("plain").unwrap();
        assert!(plain.ends_with("hello height=7\n"), "{plain}");
        let json = written("json").unwrap();
        let json: serde_json::Value = serde_json::from_str(&json).unwrap();
        assert_eq!(json["message"], "hello");
        assert_eq!(
            (&json["level"], &json["height"]),
            (&"INFO".into(), &7.into())
        );
        let err = written("text").unwrap_err().to_string();
        assert!(err.contains("log_format \"text\""), "{err}");
    }
}
