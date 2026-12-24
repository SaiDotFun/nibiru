//! A new process shares the open files of this one, and so their locks, until it
//! runs its program. A test that gives up a lock and takes it again could then
//! find it held by the process that another test starts.

use std::io::Result;
use std::process::{Child, Command};
use std::sync::{Mutex, PoisonError};

static STARTING: Mutex<()> = Mutex::new(());

/// Starts a program. Every test here must use this instead of `spawn`, which
/// returns when the program runs.
pub(crate) fn spawn(command: &mut Command) -> Result<Child> {
    let _one = STARTING.lock().unwrap_or_else(PoisonError::into_inner);
    command.spawn()
}

/// Call this between giving up a lock and taking it again. Processes that start
/// later cannot share it.
pub(crate) fn released() {
    drop(STARTING.lock());
}
