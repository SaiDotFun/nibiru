use super::*;
use crate::testutil::{assert_same, collect, Rng};
use nibiru_node_types::{Error, MemStore};

#[test]
fn random_branches_match_cloned_maps() {
    for seed in 0..300 {
        let rng = &mut Rng(seed);
        let mut base = MemStore::default();
        for _ in 0..rng.below(30) {
            base.set(&rng.bytes(3), &rng.bytes(2)).unwrap();
        }
        let mut model = base.clone();
        let mut overlay = Overlay::new(&base);
        let mut open: Vec<(Checkpoint, MemStore)> = vec![];
        for _ in 0..120 {
            match rng.below(10) {
                0..=3 => {
                    let (k, v) = (rng.bytes(3), rng.bytes(2));
                    overlay.set(&k, &v).unwrap();
                    model.set(&k, &v).unwrap();
                }
                4..=6 => {
                    let k = rng.bytes(3);
                    overlay.delete(&k).unwrap();
                    model.delete(&k).unwrap();
                }
                7 => open.push((overlay.checkpoint(), model.clone())),
                n if !open.is_empty() => {
                    // Usually the innermost, sometimes several levels at once.
                    let i = open.len() - 1 - rng.below(open.len().min(2));
                    let (at, before) = open.drain(i..).next().unwrap();
                    if n == 8 {
                        overlay.commit(at);
                    } else {
                        overlay.revert(at);
                        model = before;
                    }
                }
                _ => {}
            }
            assert_same(&overlay, &model, rng, 3);
        }
        let batch = overlay.into_batch();
        apply(batch, &mut base).unwrap();
        assert_eq!(base.0, model.0, "seed {seed}");
    }
}

#[test]
fn a_nested_overlay_merges_through_trait_objects() {
    let mut store = MemStore::default();
    store.set(b"a", b"1").unwrap();
    store.set(b"b", b"1").unwrap();
    let mut outer = Overlay::new(&store);
    outer.set(b"c", b"2").unwrap();
    let parent: &mut dyn KvWrite = &mut outer;

    let mut inner = Overlay::new(&*parent);
    inner.delete(b"a").unwrap();
    inner.set(b"c", b"").unwrap();
    let batch = inner.into_batch();
    assert_eq!(parent.get(b"a").unwrap(), Some(b"1".to_vec()));
    apply(batch, parent).unwrap();

    assert_eq!(
        collect(&outer, None, None, true),
        [(b"c".to_vec(), vec![]), (b"b".to_vec(), b"1".to_vec())]
    );
}

#[test]
#[should_panic(expected = "already closed")]
fn a_checkpoint_closed_by_its_parent_cannot_be_reverted() {
    let store = MemStore::default();
    let mut overlay = Overlay::new(&store);
    let outer = overlay.checkpoint();
    let inner = overlay.checkpoint();
    overlay.commit(outer);
    let _unrelated = overlay.checkpoint();
    overlay.revert(inner);
}

/// Yields one record and then fails, like a store with an unreadable page.
struct Failing;

impl KvRead for Failing {
    fn get(&self, _: &[u8]) -> Result<Option<Vec<u8>>> {
        Err(Error::Store("unreadable".into()))
    }
    fn range<'a>(
        &'a self,
        _: Option<&[u8]>,
        _: Option<&[u8]>,
        _: bool,
    ) -> Result<RecordIter<'a>> {
        let first = Ok((b"a".to_vec(), vec![]));
        let error = Err(Error::Store("unreadable".into()));
        let after = Ok((b"z".to_vec(), vec![]));
        Ok(Box::new([first, error, after].into_iter()))
    }
}

#[test]
fn a_parent_error_ends_the_range() {
    let mut overlay = Overlay::new(&Failing);
    overlay.set(b"b", b"").unwrap();
    let got: Vec<_> = overlay.range(None, None, false).unwrap().collect();
    assert_eq!(got.len(), 2);
    assert!(got[0].is_ok() && got[1].is_err());
}
