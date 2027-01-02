use std::env;
use std::ffi::OsStr;
use std::fs::File;
use std::io::{self, BufReader, Write};

use anyhow::{ensure, Context, Result};
use cutover_reader::read_export;

fn main() -> Result<()> {
    let mut args = env::args_os().skip(1);
    let path = args.next();
    ensure!(args.next().is_none(), "usage: cutover-reader [FILE|-]");

    let summary = match path.as_deref() {
        Some(path) if path != OsStr::new("-") => {
            let file =
                File::open(path).with_context(|| format!("opening {path:?}"))?;
            read_export(BufReader::new(file), |_| Ok(()))?
        }
        _ => read_export(io::stdin().lock(), |_| Ok(()))?,
    };
    writeln!(io::stdout().lock(), "{}", serde_json::to_string(&summary)?)?;
    Ok(())
}
