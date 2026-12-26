use std::cmp::Ordering;
use std::iter::Peekable;
use std::ops::{Bound, Deref};

use nibiru_node_types::{Batch, KvRead, KvWrite, Record, RecordIter, Result};

/// A key and the pending write it had before a change. The outer `None` means
/// that it had none.
type Undo = (Vec<u8>, Option<Option<Vec<u8>>>);

/// Uncommitted writes over a parent view.
///
/// Branch in one of two ways:
///
/// - **Checkpoints** on one overlay, for submessages and EVM frames. Cost is
///   proportional to the writes made since the checkpoint, and reads do not
///   slow down with depth.
/// - **A new overlay** over any `&dyn KvRead`, when the caller holds only a
///   trait object. Merge with [`Overlay::into_batch`] and [`apply`], or drop
///   the overlay to discard.
///
/// `P` is any pointer to the parent: `&dyn KvRead`, `&View` or `Arc<View>`.
pub struct Overlay<P> {
    parent: P,
    writes: Batch,
    /// Every change made under a checkpoint, in order.
    undo: Vec<Undo>,
    /// Open checkpoints, outermost first: id and `undo` length when opened.
    open: Vec<(u64, usize)>,
    next_id: u64,
}

/// An open checkpoint. Close it with [`Overlay::commit`] or
/// [`Overlay::revert`].
#[must_use = "a checkpoint stays open until it is committed or reverted"]
#[derive(Debug)]
pub struct Checkpoint(u64);

impl<P> Overlay<P> {
    pub fn new(parent: P) -> Self {
        Self {
            parent,
            writes: Batch::new(),
            undo: Vec::new(),
            open: Vec::new(),
            next_id: 0,
        }
    }

    pub fn checkpoint(&mut self) -> Checkpoint {
        let id = self.next_id;
        self.next_id += 1;
        self.open.push((id, self.undo.len()));
        Checkpoint(id)
    }

    /// Keeps the writes made since `at`. They still revert with an enclosing
    /// checkpoint. Checkpoints opened after `at` close with it.
    ///
    /// # Panics
    /// If `at` was already closed by an enclosing checkpoint.
    pub fn commit(&mut self, at: Checkpoint) {
        self.close(at);
        if self.open.is_empty() {
            self.undo.clear();
        }
    }

    /// Discards the writes made since `at`, including those of checkpoints
    /// opened after it.
    ///
    /// # Panics
    /// If `at` was already closed by an enclosing checkpoint.
    pub fn revert(&mut self, at: Checkpoint) {
        let len = self.close(at);
        for (key, before) in self.undo.drain(len..).rev() {
            match before {
                Some(write) => self.writes.insert(key, write),
                None => self.writes.remove(&key),
            };
        }
    }

    fn close(&mut self, at: Checkpoint) -> usize {
        let i = self
            .open
            .iter()
            .rposition(|(id, _)| *id == at.0)
            .expect("checkpoint is already closed");
        let len = self.open[i].1;
        self.open.truncate(i);
        len
    }

    /// The pending writes, including those under open checkpoints.
    pub fn writes(&self) -> &Batch {
        &self.writes
    }

    /// Ends the overlay and returns its writes, for [`apply`] or
    /// `StateStore::commit`.
    pub fn into_batch(self) -> Batch {
        self.writes
    }

    fn write(&mut self, key: &[u8], value: Option<Vec<u8>>) {
        if self.open.is_empty() {
            self.writes.insert(key.to_vec(), value);
        } else {
            let before = self.writes.insert(key.to_vec(), value);
            self.undo.push((key.to_vec(), before));
        }
    }
}

/// Writes a branch's batch into its parent.
pub fn apply(batch: Batch, parent: &mut dyn KvWrite) -> Result<()> {
    for (key, value) in batch {
        match value {
            Some(value) => parent.set(&key, &value)?,
            None => parent.delete(&key)?,
        }
    }
    Ok(())
}

impl<P: Deref<Target: KvRead>> KvRead for Overlay<P> {
    fn get(&self, key: &[u8]) -> Result<Option<Vec<u8>>> {
        match self.writes.get(key) {
            Some(write) => Ok(write.clone()),
            None => self.parent.get(key),
        }
    }

    fn range<'a>(
        &'a self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        reverse: bool,
    ) -> Result<RecordIter<'a>> {
        if matches!((start, end), (Some(s), Some(e)) if s >= e) {
            return Ok(Box::new(std::iter::empty()));
        }
        let parent = self.parent.range(start, end, reverse)?;
        let bounds = (
            start.map_or(Bound::Unbounded, Bound::Included),
            end.map_or(Bound::Unbounded, Bound::Excluded),
        );
        let writes = self
            .writes
            .range::<[u8], _>(bounds)
            .map(|(k, v)| Ok((k.clone(), v.clone())));
        Ok(if reverse {
            Box::new(Merge::new(writes.rev(), parent, true))
        } else {
            Box::new(Merge::new(writes, parent, false))
        })
    }
}

impl<P: Deref<Target: KvRead>> KvWrite for Overlay<P> {
    fn set(&mut self, key: &[u8], value: &[u8]) -> Result<()> {
        self.write(key, Some(value.to_vec()));
        Ok(())
    }

    fn delete(&mut self, key: &[u8]) -> Result<()> {
        self.write(key, None);
        Ok(())
    }
}

type Write = (Vec<u8>, Option<Vec<u8>>);

/// Two ordered iterators merged, with writes hiding parent records. An error
/// from either ends the iteration.
pub(crate) struct Merge<'a, W: Iterator<Item = Result<Write>>> {
    writes: Peekable<W>,
    parent: Peekable<RecordIter<'a>>,
    reverse: bool,
    failed: bool,
}

impl<'a, W: Iterator<Item = Result<Write>>> Merge<'a, W> {
    pub(crate) fn new(writes: W, parent: RecordIter<'a>, reverse: bool) -> Self {
        Self {
            writes: writes.peekable(),
            parent: parent.peekable(),
            reverse,
            failed: false,
        }
    }

    fn step(&mut self) -> Option<Result<Record>> {
        loop {
            let order = match (self.writes.peek(), self.parent.peek()) {
                (Some(Ok((w, _))), Some(Ok((p, _)))) if self.reverse => p.cmp(w),
                (Some(Ok((w, _))), Some(Ok((p, _)))) => w.cmp(p),
                (Some(Err(_)), _) | (Some(_), None) => Ordering::Less,
                (_, Some(Err(_))) | (None, _) => Ordering::Greater,
            };
            if order == Ordering::Greater {
                return self.parent.next();
            }
            if order == Ordering::Equal {
                self.parent.next();
            }
            match self.writes.next()? {
                Ok((key, Some(value))) => return Some(Ok((key, value))),
                Ok((_, None)) => {}
                Err(e) => return Some(Err(e)),
            }
        }
    }
}

impl<'a, W: Iterator<Item = Result<Write>>> Iterator for Merge<'a, W> {
    type Item = Result<Record>;

    fn next(&mut self) -> Option<Self::Item> {
        if self.failed {
            return None;
        }
        let item = self.step();
        self.failed = matches!(item, Some(Err(_)));
        item
    }
}

#[cfg(test)]
#[path = "overlay_test.rs"]
mod tests;
