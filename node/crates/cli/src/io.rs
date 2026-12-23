//! The streams of one command, and Go's rules for reading answers from them.

use std::io::{self, BufRead, Write};

use anyhow::{bail, ensure, Result};

pub struct Io<'a> {
    pub input: &'a mut dyn BufRead,
    pub out: &'a mut dyn Write,
    pub err: &'a mut dyn Write,
    /// Whether `input` is a terminal. Prompts appear only there.
    pub terminal: bool,
}

const MIN_PASSWORD: usize = 8;

impl Io<'_> {
    fn line(&mut self) -> Result<String> {
        let mut line = String::new();
        if self.input.read_line(&mut line)? == 0 {
            bail!("EOF");
        }
        Ok(line.trim().to_owned())
    }

    pub fn string(&mut self, prompt: &str) -> Result<String> {
        if self.terminal {
            writeln!(self.err, "> {prompt}")?;
        }
        self.line()
    }

    pub fn confirm(&mut self, prompt: &str) -> Result<bool> {
        if self.terminal {
            write!(self.err, "{prompt} [y/N]: ")?;
            self.err.flush()?;
        }
        Ok(self.line()?.to_lowercase().starts_with('y'))
    }

    /// Does not show what is typed at a terminal.
    pub fn password(&mut self, prompt: &str) -> Result<String> {
        let password = if self.terminal {
            write!(self.err, "{prompt}")?;
            self.err.flush()?;
            rpassword::read_password()?
        } else {
            self.line()?
        };
        ensure!(
            password.len() >= MIN_PASSWORD,
            "password must be at least {MIN_PASSWORD} characters"
        );
        Ok(password)
    }
}

/// Random bytes from the operating system.
pub fn random<const N: usize>() -> Result<[u8; N]> {
    let mut bytes = [0; N];
    getrandom::getrandom(&mut bytes).map_err(io::Error::from)?;
    Ok(bytes)
}
