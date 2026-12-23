//! Joins ordered streams into one ordered stream.

use std::collections::BTreeMap;

use nibiru_search_types::{Error, Position, Result};

pub type Stream<T> = Box<dyn Iterator<Item = Result<(Position, T)>>>;

struct Merge<T> {
    streams: Vec<Stream<T>>,
    /// The next item of each stream that has one.
    heads: BTreeMap<(Position, usize), T>,
    failed: Option<Error>,
    reverse: bool,
}

/// Every stream must already be in the direction `reverse` asks for.
pub fn merge<T: 'static>(
    mut streams: Vec<Stream<T>>,
    reverse: bool,
) -> Stream<T> {
    if streams.len() == 1 {
        return streams.remove(0);
    }
    let count = streams.len();
    let mut merged = Merge {
        streams,
        heads: BTreeMap::new(),
        failed: None,
        reverse,
    };
    for i in 0..count {
        merged.advance(i);
    }
    Box::new(merged)
}

impl<T> Merge<T> {
    fn advance(&mut self, i: usize) {
        match self.streams[i].next() {
            Some(Ok((position, item))) => {
                self.heads.insert((position, i), item);
            }
            Some(Err(e)) => self.failed = Some(e),
            None => {}
        }
    }
}

impl<T> Iterator for Merge<T> {
    type Item = Result<(Position, T)>;

    fn next(&mut self) -> Option<Self::Item> {
        if let Some(e) = self.failed.take() {
            // A missing head would break the order, so nothing may follow.
            self.heads.clear();
            return Some(Err(e));
        }
        let ((position, i), item) = if self.reverse {
            self.heads.pop_last()
        } else {
            self.heads.pop_first()
        }?;
        self.advance(i);
        Some(Ok((position, item)))
    }
}
