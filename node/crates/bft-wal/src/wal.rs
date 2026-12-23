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
/// The oldest files go when all together are larger than this, but never the
/// one with the last end of a height, nor what follows it.
const MAX_TOTAL: u64 = 1024 * 1024 * 1024;

/// The consensus log. To recover after a crash, the driver replays what
/// follows the last [`Record::EndHeight`]:
///
/// 1. Open the log and call [`Wal::after_end_height`] for the last height.
/// 2. Read to the end. On [`Error::Corrupted`](crate::Error::Corrupted) in
///    either step, drop the `Wal`, call [`repair`] once and start again. If it
///    is still corrupted, stop: this node's own messages may be lost.
pub struct Wal {
    path: PathBuf,
    file: BufWriter<File>,
    size: u64,
    max_file: u64,
    max_total: u64,
    /// The current file has the end of a height.
    has_end: bool,
    /// The number of the last old file that has one, if known.
    last_end: Option<u64>,
    /// The file may end inside a record, so nothing may follow.
    failed: bool,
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
        // Otherwise a power cut could take a new directory, and the log with it.
        sync_directory(directory(&path))?;
        let file = open_current(&path)?;
        let size = file.get_ref().metadata()?.len();
        let mut wal = Self {
            path,
            file,
            size,
            max_file,
            max_total,
            has_end: false,
            last_end: None,
            failed: false,
        };
        if size == 0 && old_files(&wal.path)?.is_empty() {
            wal.write_sync(Record::EndHeight(0))?;
        }
        Ok(wal)
    }

    /// Adds a record without waiting for the disk. The driver calls
    /// [`Self::sync`] at least every two seconds. After a failure to write or
    /// to sync, every later call fails too.
    pub fn write(&mut self, record: Record) -> Result<()> {
        let ends = matches!(record, Record::EndHeight(_));
        let data = Entry {
            time: now(),
            record,
        }
        .encode()?;
        self.unless_failed(|wal| {
            wal.file.write_all(&data)?;
            wal.size += data.len() as u64;
            wal.has_end |= ends;
            Ok(())
        })
    }

    fn unless_failed(
        &mut self,
        work: impl FnOnce(&mut Self) -> Result<()>,
    ) -> Result<()> {
        if self.failed {
            let reason = "an earlier write to the consensus log failed";
            return Err(io::Error::other(reason).into());
        }
        let result = work(self);
        self.failed = result.is_err();
        result
    }

    /// Everything written so far survives a crash once this returns.
    pub fn sync(&mut self) -> Result<()> {
        self.unless_failed(|wal| {
            wal.file.flush()?;
            wal.file.get_ref().sync_all()?;
            if wal.size >= wal.max_file {
                wal.rotate()?;
            }
            Ok(())
        })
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
        if std::mem::take(&mut self.has_end) {
            self.last_end = Some(index);
        }

        let mut total = 0;
        for (index, path) in old.iter().rev() {
            total += fs::metadata(path)?.len();
            // Replay needs everything since the last end of a height.
            let needed = self.last_end.is_none_or(|end| *index >= end);
            if total > self.max_total && !needed {
                fs::remove_file(path)?;
            }
        }
        sync_directory(&self.path)?;
        Ok(())
    }

    /// Finds the end of `height` and returns what follows it, or `None` if the
    /// log does not have it. Skips damaged records on the way, but fails if one
    /// of them may have been the end of `height`.
    pub fn after_end_height(&mut self, height: i64) -> Result<Option<Reader>> {
        self.sync()?;
        let mut paths: Vec<_> = old_files(&self.path)?
            .into_iter()
            .map(|(_, path)| path)
            .collect();
        paths.push(self.path.clone());
        let mut damage = None;
        // The height is usually in the last file.
        for first in (0..paths.len()).rev() {
            let mut reader = Reader::new(paths[first..].to_vec());
            let mut last_seen = 0;
            damage = None;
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
                        if h < height {
                            damage = None; // it was before `height`
                        }
                    }
                    Ok(Some(_)) => {}
                    Err(e @ crate::Error::Corrupted(_)) => damage = Some(e),
                    Err(e) => return Err(e),
                }
            }
            if 0 < last_seen && last_seen < height {
                break; // older files have only lower heights
            }
        }
        damage.map_or(Ok(None), Err)
    }
}

/// Cuts off what follows the last readable record of the current file, such as
/// a record that a crash interrupted. Returns how many bytes that was. The old
/// file stays next to it as `wal.CORRUPTED`.
///
/// Never drops a readable record: a damaged one before it stays, and is reported
/// again by the next read. Fails without a change if it cannot tell where the
/// records behind the damage start.
pub fn repair(path: &Path) -> Result<u64> {
    let data = fs::read(path)?;
    let (mut position, mut good) = (0, 0);
    loop {
        let rest = &data[position..];
        // After a power loss, a file can end in zeros.
        if rest.len() < 8 || rest.iter().all(|byte| *byte == 0) {
            break;
        }
        let head = rest[..8].try_into().expect("8 bytes");
        let Ok((checksum, len)) = parse_head(head) else {
            return Err(corrupted(format!(
                "{}: cannot find the records after byte {position}",
                path.display()
            )));
        };
        let Some(record) = rest[8..].get(..len) else {
            break;
        };
        position += 8 + len;
        if parse_record(checksum, record).is_ok() {
            good = position;
        }
    }

    let saved = with_suffix(path, ".CORRUPTED");
    fs::copy(path, &saved)?;
    File::open(&saved)?.sync_all()?;
    sync_directory(path)?;
    let file = OpenOptions::new().write(true).open(path)?;
    file.set_len(good as u64)?;
    file.sync_all()?;
    Ok((data.len() - good) as u64)
}

/// The checksum and the length of a record.
fn parse_head(head: [u8; 8]) -> Result<(u32, usize)> {
    let [a, b, c, d, len @ ..] = head;
    let len = u32::from_be_bytes(len) as usize;
    if len == 0 || len > MAX_RECORD {
        return Err(corrupted(format!("record has {len} bytes")));
    }
    Ok((u32::from_be_bytes([a, b, c, d]), len))
}

fn parse_record(checksum: u32, data: &[u8]) -> Result<Entry> {
    if crc32c(data) != checksum {
        return Err(corrupted("wrong checksum"));
    }
    Entry::decode(data)
}

/// Reads records in order, across the files of the log.
pub struct Reader {
    current: Option<BufReader<File>>,
    next: VecDeque<PathBuf>,
}

impl Reader {
    fn new(paths: Vec<PathBuf>) -> Self {
        Self {
            current: None,
            next: paths.into(),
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
        let (checksum, len) = parse_head(head)?;
        let mut data = vec![0; len];
        let n = self.fill(&mut data)?;
        if n < len {
            return Err(corrupted(format!("only {n} of {len} bytes")));
        }
        parse_record(checksum, &data).map(Some)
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
