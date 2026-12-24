use std::fs::{self, DirBuilder, File, OpenOptions};
use std::io::{self, Write};
use std::os::unix::fs::{DirBuilderExt, OpenOptionsExt};
use std::path::{Path, PathBuf};

pub type Result<T> = std::result::Result<T, Error>;

#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error(transparent)]
    Io(#[from] io::Error),
    /// The log is damaged here. Reading can go on behind the damage.
    #[error("consensus log is corrupted: {0}")]
    Corrupted(String),
    #[error("log record has {0} bytes")]
    TooLarge(usize),
    #[error("{}: {reason}", path.display())]
    BadFile { path: PathBuf, reason: String },
    /// Signing would risk a double signature.
    #[error("refused to sign: {0}")]
    Refused(String),
}

pub(crate) fn directory(path: &Path) -> &Path {
    match path.parent() {
        Some(dir) if dir != Path::new("") => dir,
        _ => Path::new("."),
    }
}

/// Makes created, renamed and removed files in `path`'s directory durable.
pub(crate) fn sync_directory(path: &Path) -> io::Result<()> {
    File::open(directory(path))?.sync_all()
}

/// Creates `dir` and what is missing above it. Without the syncs a power cut
/// could take a new directory, and all that is in it.
pub(crate) fn create_directory(dir: &Path) -> io::Result<()> {
    let above = directory(dir);
    if !above.is_dir() {
        create_directory(above)?;
    }
    DirBuilder::new().recursive(true).mode(0o700).create(dir)?;
    sync_directory(dir)
}

pub(crate) fn with_suffix(path: &Path, suffix: &str) -> PathBuf {
    let mut name = path.as_os_str().to_owned();
    name.push(suffix);
    name.into()
}

/// After a crash the file has either its old or its new content.
pub(crate) fn write_atomic(path: &Path, data: &[u8]) -> io::Result<()> {
    let temporary = with_suffix(path, ".tmp");
    // A file left by a crash might have other permissions.
    match fs::remove_file(&temporary) {
        Err(e) if e.kind() != io::ErrorKind::NotFound => return Err(e),
        _ => {}
    }
    let mut file = OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(0o600)
        .open(&temporary)?;
    file.write_all(data)?;
    file.sync_all()?;
    fs::rename(&temporary, path)?;
    sync_directory(path)
}
