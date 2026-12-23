//! Blocks from `search/export`, which reads the databases of a stopped node.

use nibiru_search_codec::decode_block;
use nibiru_search_types::{BlockRecord, BlockSource, Error, Result};
use std::io::{BufReader, Read, Write};
use std::process::{Command, Stdio};

/// A running exporter. It exits when this is dropped.
pub struct Export {
    requests: Box<dyn Write + Send>,
    frames: Box<dyn Read + Send>,
    latest: u64,
}

impl Export {
    /// Starts the exporter, on this machine or through `ssh`.
    pub fn spawn(command: &mut Command) -> Result<Self> {
        let child = command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()
            .map_err(|e| Error::Source(format!("start the exporter: {e}")))?;
        let (Some(requests), Some(frames)) = (child.stdin, child.stdout) else {
            return Err(Error::Source("the exporter has no pipes".into()));
        };
        Self::new(requests, BufReader::with_capacity(1 << 20, frames))
    }

    fn new(
        requests: impl Write + Send + 'static,
        frames: impl Read + Send + 'static,
    ) -> Result<Self> {
        let mut export = Export {
            requests: Box::new(requests),
            frames: Box::new(frames),
            latest: 0,
        };
        let (b'L', height) = export.frame().map_err(stopped)? else {
            return Err(Error::Source("not an exporter".into()));
        };
        export.latest = height
            .try_into()
            .map(u64::from_be_bytes)
            .map_err(|_| Error::Source("not an exporter".into()))?;
        Ok(export)
    }

    fn frame(&mut self) -> std::io::Result<(u8, Vec<u8>)> {
        let mut head = [0; 5];
        self.frames.read_exact(&mut head)?;
        let [kind, len @ ..] = head;
        let len = u32::from_be_bytes(len).into();
        // Grows as bytes arrive, so a false length cannot reserve memory.
        let mut payload = Vec::new();
        if (&mut self.frames).take(len).read_to_end(&mut payload)? as u64 != len
        {
            return Err(std::io::ErrorKind::UnexpectedEof.into());
        }
        Ok((kind, payload))
    }
}

fn stopped(e: std::io::Error) -> Error {
    Error::Source(format!("the exporter stopped, see its stderr: {e}"))
}

impl BlockSource for Export {
    fn latest(&mut self) -> Result<u64> {
        Ok(self.latest)
    }

    fn fetch(&mut self, from: u64, max: usize) -> Result<Vec<BlockRecord>> {
        if max == 0 {
            return Ok(Vec::new());
        }
        if from > self.latest {
            return Err(Error::Source(format!(
                "height {from} is above the export, which ends at {}",
                self.latest
            )));
        }
        let to = self.latest.min(from.saturating_add(max as u64 - 1));
        writeln!(self.requests, "{from} {to}")
            .and_then(|()| self.requests.flush())
            .map_err(stopped)?;
        let mut blocks = Ok(Vec::new());
        loop {
            let (kind, payload) = self.frame().map_err(stopped)?;
            match kind {
                // After a bad block, read on to the end of this answer.
                b'B' => {
                    if let Ok(run) = &mut blocks {
                        match decode_block(&payload) {
                            Ok(block) => run.push(block),
                            Err(e) => blocks = Err(e.into()),
                        }
                    }
                }
                b'.' => return blocks,
                b'E' => {
                    let reason = String::from_utf8_lossy(&payload);
                    return Err(Error::Source(reason.into_owned()));
                }
                _ => return Err(Error::Source(format!("unknown frame {kind}"))),
            }
        }
    }
}

#[cfg(test)]
#[path = "export_test.rs"]
mod tests;
