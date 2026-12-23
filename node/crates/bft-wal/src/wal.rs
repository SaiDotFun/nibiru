use std::collections::VecDeque;
use std::fs::{self, DirBuilder, File, OpenOptions};
use std::io::{self, BufReader, BufWriter, Read, Write};
use std::os::unix::fs::{DirBuilderExt, OpenOptionsExt};
use std::path::{Path, PathBuf};
use std::time::SystemTime;

use nibiru_bft_types::Time;

use crate::error::{directory, sync_directory, with_suffix};
use crate::record::{corrupted, crc32c, MAX_RECORD};
use crate::{Entry, Record, Result};

/// The current file moves to `wal.000`, `wal.001` and so on at this size.
const MAX_FILE: u64 = 10 * 1024 * 1024;
/// The oldest files go when all together are larger than this.
const MAX_TOTAL: u64 = 1024 * 1024 * 1024;

/// The consensus log. To recover after a crash, the driver replays what
/// follows the last [`Record::EndHeight`]:
///
/// 1. Open the log and call [`Wal::after_end_height`] for the last height.
/// 2. Read to the end. On [`Error::Corrupted`](crate::Error::Corrupted), drop
///    the `Wal`, call [`repair`] once and start again.
pub struct Wal {
    path: PathBuf,
    file: BufWriter<File>,
    size: u64,
    max_file: u64,
    max_total: u64,
}

impl Wal {
    /// Opens or creates the log. A new one starts with the end of height 0.
    pub fn open(path: impl Into<PathBuf>) -> Result<Self> {
        Self::with_limits(path.into(), MAX_FILE, MAX_TOTAL)
    }

    pub(crate) fn with_limits(
        path: PathBuf,
        max_file: u64,
        max_total: u64,
    ) -> Result<Self> {
        DirBuilder::new()
            .recursive(true)
            .mode(0o700)
            .create(directory(&path))?;
        let file = open_current(&path)?;
        let size = file.get_ref().metadata()?.len();
        let mut wal = Self {
            path,
            file,
            size,
            max_file,
            max_total,
        };
        if size == 0 && old_files(&wal.path)?.is_empty() {
            wal.write_sync(Record::EndHeight(0))?;
        }
        Ok(wal)
    }

    /// Adds a record without waiting for the disk. The driver calls
    /// [`Self::sync`] at least every two seconds.
    pub fn write(&mut self, record: Record) -> Result<()> {
        let data = Entry {
            time: now(),
            record,
        }
        .encode()?;
        self.file.write_all(&data)?;
        self.size += data.len() as u64;
        Ok(())
    }

    /// Everything written so far survives a crash once this returns.
    pub fn sync(&mut self) -> Result<()> {
        self.file.flush()?;
        self.file.get_ref().sync_all()?;
        if self.size >= self.max_file {
            self.rotate()?;
        }
        Ok(())
    }

    /// For this node's own messages and [`Record::EndHeight`].
    pub fn write_sync(&mut self, record: Record) -> Result<()> {
        self.write(record)?;
        self.sync()
    }

    fn rotate(&mut self) -> Result<()> {
        let mut old = old_files(&self.path)?;
        let index = old.last().map_or(0, |(index, _)| index + 1);
        let to = with_suffix(&self.path, &format!(".{index:03}"));
        fs::rename(&self.path, &to)?;
        old.push((index, to));
        self.file = open_current(&self.path)?;
        self.size = 0;

        let mut total = 0;
        for (_, path) in old.iter().rev() {
            total += fs::metadata(path)?.len();
            if total > self.max_total {
                fs::remove_file(path)?;
            }
        }
        sync_directory(&self.path)?;
        Ok(())
    }

    /// Finds the end of `height` and returns what follows it, or `None` if the
    /// log does not have it. Skips damaged records on the way.
    pub fn after_end_height(&mut self, height: i64) -> Result<Option<Reader>> {
        self.sync()?;
        let mut paths: Vec<_> = old_files(&self.path)?
            .into_iter()
            .map(|(_, path)| path)
            .collect();
        paths.push(self.path.clone());
        // The height is usually in the last file.
        for first in (0..paths.len()).rev() {
            let mut reader = Reader::new(paths[first..].to_vec());
            let mut last_seen = 0;
            loop {
                match reader.next_entry() {
                    Ok(None) => break,
                    Ok(Some(Entry {
                        record: Record::EndHeight(h),
                        ..
                    })) => {
                        if h == height {
                            return Ok(Some(reader));
                        }
                        last_seen = h;
                    }
                    Ok(Some(_)) | Err(crate::Error::Corrupted(_)) => {}
                    Err(e) => return Err(e),
                }
            }
            if 0 < last_seen && last_seen < height {
                break; // older files have only lower heights
            }
        }
        Ok(None)
    }
}

/// Cuts the current log file at its first damaged record. The damaged file
/// stays next to it as `wal.CORRUPTED`.
pub fn repair(path: &Path) -> Result<()> {
    let saved = with_suffix(path, ".CORRUPTED");
    fs::copy(path, &saved)?;
    File::open(&saved)?.sync_all()?;
    sync_directory(path)?;

    let mut reader = Reader::new(vec![path.to_owned()]);
    let mut good = 0;
    loop {
        match reader.next_entry() {
            Ok(Some(_)) => good = reader.position,
            Ok(None) | Err(crate::Error::Corrupted(_)) => break,
            Err(e) => return Err(e),
        }
    }
    let file = OpenOptions::new().write(true).open(path)?;
    file.set_len(good)?;
    Ok(file.sync_all()?)
}

/// Reads records in order, across the files of the log.
pub struct Reader {
    current: Option<BufReader<File>>,
    next: VecDeque<PathBuf>,
    position: u64,
}

impl Reader {
    fn new(paths: Vec<PathBuf>) -> Self {
        Self {
            current: None,
            next: paths.into(),
            position: 0,
        }
    }

    /// `None` at the end of the log. After `Corrupted`, the next call goes on
    /// behind the damaged record as far as its length can be known.
    pub fn next_entry(&mut self) -> Result<Option<Entry>> {
        let mut head = [0; 8];
        match self.fill(&mut head)? {
            0 => return Ok(None),
            8 => {}
            n => return Err(corrupted(format!("only {n} bytes of a header"))),
        }
        let [a, b, c, d, len @ ..] = head;
        let len = u32::from_be_bytes(len) as usize;
        if len == 0 || len > MAX_RECORD {
            return Err(corrupted(format!("record has {len} bytes")));
        }
        let mut data = vec![0; len];
        let n = self.fill(&mut data)?;
        if n < len {
            return Err(corrupted(format!("only {n} of {len} bytes")));
        }
        if crc32c(&data) != u32::from_be_bytes([a, b, c, d]) {
            return Err(corrupted("wrong checksum"));
        }
        Entry::decode(&data).map(Some)
    }

    /// Reads until `buf` is full or the last file ends.
    fn fill(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        let mut filled = 0;
        while filled < buf.len() {
            let Some(file) = &mut self.current else {
                let Some(path) = self.next.pop_front() else {
                    break;
                };
                self.current = Some(BufReader::new(File::open(path)?));
                continue;
            };
            match file.read(&mut buf[filled..]) {
                Ok(0) => self.current = None,
                Ok(n) => filled += n,
                Err(e) if e.kind() == io::ErrorKind::Interrupted => {}
                Err(e) => return Err(e),
            }
        }
        self.position += filled as u64;
        Ok(filled)
    }
}

fn open_current(path: &Path) -> io::Result<BufWriter<File>> {
    let file = OpenOptions::new()
        .append(true)
        .create(true)
        .mode(0o600)
        .open(path)?;
    sync_directory(path)?;
    Ok(BufWriter::new(file))
}

/// The numbered files, oldest first.
fn old_files(path: &Path) -> io::Result<Vec<(u64, PathBuf)>> {
    let prefix = format!(
        "{}.",
        path.file_name().unwrap_or_default().to_string_lossy()
    );
    let mut files = Vec::new();
    for file in fs::read_dir(directory(path))? {
        let file = file?;
        let name = file.file_name();
        let Some(index) = name.to_str().and_then(|n| n.strip_prefix(&prefix))
        else {
            continue;
        };
        if index.len() >= 3 && index.bytes().all(|b| b.is_ascii_digit()) {
            if let Ok(index) = index.parse() {
                files.push((index, file.path()));
            }
        }
    }
    files.sort_unstable();
    Ok(files)
}

fn now() -> Time {
    let nanos = SystemTime::now()
        .duration_since(SystemTime::UNIX_EPOCH)
        .map_or(0, |d| d.as_nanos() as i64);
    Time::from_unix_nanos(nanos)
}

#[cfg(test)]
#[path = "wal_test.rs"]
mod wal_test;
