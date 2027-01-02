use std::ops::{Deref, DerefMut};

use nibiru_node_types::{KvRead, KvWrite, RecordIter, Result};

use crate::store_key;

/// One store inside the flat key space. Keys passed in and returned are the
/// store's own, without the store prefix.
///
/// `P` is any pointer to the whole space: `&dyn KvRead` for reads, `&mut dyn
/// KvWrite` for reads and writes.
pub struct Scoped<P> {
    space: P,
    prefix: Vec<u8>,
}

impl<P> Scoped<P> {
    pub fn new(space: P, store: &str) -> Self {
        Self {
            space,
            prefix: store_key(store, b""),
        }
    }

    fn key(&self, key: &[u8]) -> Vec<u8> {
        [&self.prefix, key].concat()
    }
}

impl<P: Deref<Target: KvRead>> KvRead for Scoped<P> {
    fn get(&self, key: &[u8]) -> Result<Option<Vec<u8>>> {
        self.space.get(&self.key(key))
    }

    fn range<'a>(
        &'a self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        reverse: bool,
    ) -> Result<RecordIter<'a>> {
        let lo = self.key(start.unwrap_or_default());
        let hi = end.map_or_else(
            || {
                // The prefix ends in 0x01, so this cannot overflow.
                let mut hi = self.prefix.clone();
                *hi.last_mut().expect("prefix has a terminator") += 1;
                hi
            },
            |end| self.key(end),
        );
        let cut = self.prefix.len();
        let records = self.space.range(Some(&lo), Some(&hi), reverse)?;
        Ok(Box::new(records.map(move |r| {
            r.map(|(mut k, v)| {
                k.drain(..cut);
                (k, v)
            })
        })))
    }
}

impl<P: DerefMut<Target: KvWrite>> KvWrite for Scoped<P> {
    fn set(&mut self, key: &[u8], value: &[u8]) -> Result<()> {
        let key = self.key(key);
        self.space.set(&key, value)
    }

    fn delete(&mut self, key: &[u8]) -> Result<()> {
        let key = self.key(key);
        self.space.delete(&key)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testutil::collect;
    use nibiru_node_types::MemStore;

    #[test]
    fn a_scope_sees_only_its_own_store() {
        let mut space = MemStore::default();
        // "a" and "a\0" are neighbors in the flat space.
        for store in ["a", "a\0", "b"] {
            let dyn_space: &mut dyn KvWrite = &mut space;
            let mut s = Scoped::new(dyn_space, store);
            for k in [&b""[..], b"\0", b"k", b"\xff\xff"] {
                s.set(k, store.as_bytes()).unwrap();
            }
        }
        Scoped::new(&mut space, "a").delete(b"k").unwrap();

        let read: &dyn KvRead = &space;
        let a = Scoped::new(read, "a");
        let keys = |start, end, rev| -> Vec<Vec<u8>> {
            collect(&a, start, end, rev)
                .into_iter()
                .map(|(k, v)| {
                    assert_eq!(v, b"a");
                    k
                })
                .collect()
        };
        assert_eq!(keys(None, None, false), [&b""[..], b"\0", b"\xff\xff"]);
        assert_eq!(keys(None, None, true), [&b"\xff\xff"[..], b"\0", b""]);
        assert_eq!(keys(Some(b"\0"), Some(b"\xff"), false), [b"\0"]);
        assert_eq!(a.get(b"k").unwrap(), None);
        assert_eq!(
            Scoped::new(read, "b").get(b"k").unwrap(),
            Some(b"b".to_vec())
        );
    }
}
