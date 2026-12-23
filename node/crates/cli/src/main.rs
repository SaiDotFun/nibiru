use std::io::{self, IsTerminal};
use std::process::ExitCode;

use nibiru_node_cli::{run, Io};

fn main() -> ExitCode {
    let terminal = io::stdin().is_terminal();
    let mut io = Io {
        input: &mut io::stdin().lock(),
        out: &mut io::stdout().lock(),
        err: &mut io::stderr().lock(),
        terminal,
    };
    ExitCode::from(run(std::env::args_os(), &mut io))
}
