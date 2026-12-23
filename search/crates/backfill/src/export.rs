//! Blocks from `search/export`, which reads the databases of a stopped node.

use nibiru_search_codec::decode_block;
use nibiru_search_types::{BlockRecord, BlockSource, Error, Result};
use std::io::{BufReader, Read, Write};
use std::process::{Child, Command, Stdio};

/// Failures in a row before a broken exporter ends the backfill.
const MAX_FAILURES: u32 = 5;

/// An exporter process. If it stops, the next `fetch` starts it again.
pub struct Export {
    start: Box<dyn FnMut() -> Result<Pipes> + Send>,
    running: Option<Pipes>,
    base: u64,
    latest: u64,
    failures: u32,
}

struct Pipes {
    requests: Box<dyn Write + Send>,
    frames: Box<dyn Read + Send>,
    /// Ends the process when dropped.
    _process: Option<Process>,
}

struct Process(Child);

impl Drop for Process {
    fn drop(&mut self) {
        // It may have ended already. Waiting removes it from the process table.
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

impl Pipes {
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

impl Export {
    /// Starts the exporter, on this machine or through `ssh`.
    pub fn spawn(mut command: Command) -> Result<Self> {
        command.stdin(Stdio::piped()).stdout(Stdio::piped());
        Self::new(move || {
            let mut child = command
                .spawn()
                .map_err(|e| Error::Source(format!("start the exporter: {e}")))?;
            let pipes = (child.stdin.take(), child.stdout.take());
            let process = Process(child);
            let (Some(requests), Some(frames)) = pipes else {
                return Err(Error::Source("the exporter has no pipes".into()));
            };
            Ok(Pipes {
                requests: Box::new(requests),
                frames: Box::new(BufReader::with_capacity(1 << 20, frames)),
                _process: Some(process),
            })
        })
    }

    fn new(
        start: impl FnMut() -> Result<Pipes> + Send + 'static,
    ) -> Result<Self> {
        let mut export = Export {
            start: Box::new(start),
            running: None,
            base: 0,
            latest: 0,
            failures: 0,
        };
        export.restart()?;
        Ok(export)
    }

    /// The lowest height in the export. The node may have pruned older blocks.
    pub fn base(&self) -> u64 {
        self.base
    }

    fn restart(&mut self) -> Result<()> {
        let mut pipes = (self.start)()?;
        let (kind, heights) = pipes.frame().map_err(stopped)?;
        let (b'L', Ok(heights)) = (kind, <[u8; 16]>::try_from(heights)) else {
            return Err(Error::Source("not an exporter".into()));
        };
        let heights = u128::from_be_bytes(heights);
        self.base = (heights >> 64) as u64;
        self.latest = heights as u64;
        self.running = Some(pipes);
        Ok(())
    }

    /// The outer error means that the process cannot be used any more. The inner
    /// one is its answer to this request.
    fn ask(&mut self, from: u64, to: u64) -> Result<Result<Vec<BlockRecord>>> {
        if self.running.is_none() {
            self.restart()?;
        }
        let Some(pipes) = &mut self.running else {
            return Err(Error::Source("the exporter is not running".into()));
        };
        writeln!(pipes.requests, "{from} {to}")
            .and_then(|()| pipes.requests.flush())
            .map_err(stopped)?;
        let mut blocks = Ok(Vec::new());
        loop {
            let (kind, payload) = pipes.frame().map_err(stopped)?;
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
                b'.' => return Ok(blocks),
                b'E' => {
                    let reason = String::from_utf8_lossy(&payload);
                    return Ok(Err(Error::Source(reason.into_owned())));
                }
                _ => {
                    return Err(Error::Source(format!("unknown frame {kind}")))
                }
            }
        }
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
        match self.ask(from, to) {
            Ok(answer) => {
                self.failures = 0;
                answer
            }
            Err(e) => {
                self.running = None;
                self.failures += 1;
                if self.failures < MAX_FAILURES {
                    // The caller waits longer before each new try.
                    return Err(e);
                }
                // Only `Error::Source` is tried again, so this ends the job.
                Err(Error::Storage(format!(
                    "gave up after {MAX_FAILURES} failures in a row: {e}"
                )))
            }
        }
    }
}

/// History from an export, and from a node for the heights above it. A copy of a
/// stopped node always ends below the block at which the backfill starts.
pub struct ExportAndNode<S> {
    export: Export,
    node: S,
}

impl<S: BlockSource> ExportAndNode<S> {
    /// Fails if the export starts above `first_height`, the lowest to index.
    pub fn new(export: Export, node: S, first_height: u64) -> Result<Self> {
        let base = export.base();
        if base > first_height.max(1) {
            return Err(Error::Source(format!(
                "the export starts at height {base}, above the first height \
                 to index, {first_height}"
            )));
        }
        Ok(Self { export, node })
    }
}

impl<S: BlockSource> BlockSource for ExportAndNode<S> {
    fn latest(&mut self) -> Result<u64> {
        self.node.latest()
    }

    fn fetch(&mut self, from: u64, max: usize) -> Result<Vec<BlockRecord>> {
        // The export answers with a shorter run at its end, and the caller asks
        // again from there. It checks that the two sources link.
        if from <= self.export.latest {
            self.export.fetch(from, max)
        } else {
            self.node.fetch(from, max)
        }
    }
}

#[cfg(test)]
#[path = "export_test.rs"]
mod tests;
