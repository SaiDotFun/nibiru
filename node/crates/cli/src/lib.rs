//! The command-line client of the node. Its commands, flags, files and JSON
//! are those of the Go client in `x/cli`.

mod auth;
mod bank;
mod coin;
mod config;
mod context;
mod evm;
mod io;
mod keyring;
mod keys;
mod output;
mod proto_json;
mod pubkey;
mod query;
mod tx;
mod wasm;

use std::ffi::OsString;
use std::path::PathBuf;

use anyhow::Result;
use clap::error::ErrorKind;
use clap::{ArgAction, Args, CommandFactory, FromArgMatches, Parser, Subcommand};

pub use crate::io::Io;

/// Send transactions and query the chain.
#[derive(Parser)]
#[command(name = "nibiru", disable_help_subcommand = true)]
struct Cli {
    #[command(flatten)]
    global: GlobalFlags,
    #[command(subcommand)]
    command: Command,
}

#[derive(Args)]
struct GlobalFlags {
    /// Directory for config and data
    #[arg(long, global = true)]
    home: Option<PathBuf>,
    /// Accepted for scripts written for the Go client, which logs nothing here
    #[arg(long, global = true, hide = true, alias = "log_level")]
    log_level: Option<String>,
    #[arg(long, global = true, hide = true, alias = "log_format")]
    log_format: Option<String>,
    #[arg(long, global = true, hide = true, alias = "log_no_color")]
    log_no_color: bool,
    #[arg(long, global = true, hide = true)]
    trace: bool,
}

#[derive(Subcommand)]
enum Command {
    /// Manage your application's keys
    Keys(keys::KeysArgs),
    /// Transactions subcommands
    #[command(subcommand)]
    Tx(tx::TxCommand),
    /// Querying subcommands
    #[command(subcommand, alias = "q")]
    Query(query::QueryCommand),
    /// Query remote node for status
    Status {
        /// Node to connect to
        #[arg(long, short)]
        node: Option<String>,
    },
    /// Create or query the Nibiru CLI configuration file
    Config { key: Option<String>, value: Option<String> },
    /// Print the application binary version information
    Version,
}

/// Runs one command. `args` starts with the program's name. Returns the exit
/// code.
pub fn run(args: impl IntoIterator<Item = OsString>, io: &mut Io) -> u8 {
    let parsed = accept_go_flags(Cli::command()).try_get_matches_from(args);
    let cli = match parsed.and_then(|matches| Cli::from_arg_matches(&matches)) {
        Ok(cli) => cli,
        Err(e) if matches!(e.kind(), ErrorKind::DisplayHelp) => {
            return u8::from(write!(io.out, "{e}").is_err());
        }
        Err(e) => {
            let _ = write!(io.err, "{e}");
            return 1;
        }
    };
    let result = execute(cli, io).and_then(|()| Ok(io.out.flush()?));
    let Err(e) = result else { return 0 };
    let _ = writeln!(io.err, "Error: {e:#}");
    1
}

fn execute(cli: Cli, io: &mut Io) -> Result<()> {
    let home = config::home(cli.global.home)?;
    match cli.command {
        Command::Keys(args) => keys::run(args, &home, io),
        Command::Tx(command) => tx::run(command, &home, io),
        Command::Query(command) => query::run(command, &home, io),
        Command::Status { node } => query::status(node, &home, io),
        Command::Config { key, value } => config::run(key, value, &home, io),
        Command::Version => Ok(writeln!(io.out, "{}", env!("CARGO_PKG_VERSION"))?),
    }
}

/// Go's flag parser takes `--yes=false`, a repeated flag, of which the last one
/// counts, and any text as a value.
fn accept_go_flags(command: clap::Command) -> clap::Command {
    let command = command.args_override_self(true).mut_args(|arg| {
        if arg.is_positional() {
            return arg;
        }
        match arg.get_action() {
            ArgAction::SetTrue => arg
                .action(ArgAction::Set)
                .num_args(0..=1)
                .require_equals(true)
                .value_parser(clap::value_parser!(bool))
                .default_value("false")
                .default_missing_value("true")
                .hide_default_value(true)
                .hide_possible_values(true),
            ArgAction::Set | ArgAction::Append => arg.allow_hyphen_values(true),
            _ => arg,
        }
    });
    let names: Vec<_> = command.get_subcommands().map(|c| c.get_name().to_owned()).collect();
    names.into_iter().fold(command, |command, name| {
        command.mut_subcommand(name, accept_go_flags)
    })
}

#[cfg(test)]
#[path = "cli_test.rs"]
mod tests;
