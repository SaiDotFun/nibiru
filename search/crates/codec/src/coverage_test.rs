use super::*;
use proptest::{collection::vec, prelude::*};
use std::collections::BTreeSet;

fn hash(height: u64) -> [u8; 32] {
    [height as u8; 32]
}

fn link(height: u64) -> Link {
    Link {
        height,
        hash: hash(height),
        parent_hash: hash(height.wrapping_sub(1)),
    }
}

fn covering(heights: impl IntoIterator<Item = u64>) -> Coverage {
    let mut c = Coverage::default();
    for h in heights {
        c.insert(link(h), |h| Ok(hash(h))).unwrap();
    }
    c
}

fn conflict(c: &mut Coverage, block: Link) {
    let before = c.clone();
    let got = c.insert(block, |h| Ok(hash(h)));
    assert!(
        matches!(got, Err(Error::Conflict(h)) if h == block.height),
        "{got:?}"
    );
    assert_eq!(*c, before);
}

proptest! {
    /// Compares with a plain set of heights, inserted in any order and with
    /// repeats.
    #[test]
    fn matches_a_set_of_heights(
        heights in vec(0u64..40, 0..60),
        from in 0u64..45,
        to in 0u64..45,
    ) {
        let mut set = BTreeSet::new();
        let mut c = Coverage::default();
        for h in heights {
            prop_assert_eq!(c.insert(link(h), |h| Ok(hash(h))).unwrap(), set.insert(h));
        }

        let covered: Vec<u64> = c.heights().iter().flat_map(|r| r.0..=r.1).collect();
        prop_assert_eq!(&covered, &set.iter().copied().collect::<Vec<_>>());
        for r in c.ranges() {
            prop_assert_eq!((r.parent_hash, r.hash), (link(r.from).parent_hash, hash(r.to)));
        }
        prop_assert!(c.ranges().windows(2).all(|w| w[0].to + 1 < w[1].from));
        prop_assert_eq!(&Coverage::decode(&c.encode()).unwrap(), &c);

        let missing: Vec<u64> = (from..=to).filter(|h| !set.contains(h)).collect();
        let ranges: Vec<_> = gaps(&c.heights(), from, to).collect();
        let listed: Vec<u64> = ranges.iter().flat_map(|r| r.0..=r.1).collect();
        prop_assert_eq!(listed, &missing[..]);
        prop_assert!(ranges.windows(2).all(|w| w[0].1 + 1 < w[1].0));
        prop_assert_eq!(require(&c.heights(), from, to).is_ok(), missing.is_empty());
    }

    #[test]
    fn decoding_random_bytes_never_panics(mut bytes in vec(any::<u8>(), 0..300)) {
        if let Some(b) = bytes.first_mut() { *b = VERSION }
        if let Ok(c) = Coverage::decode(&bytes) {
            let _ = gaps(&c.heights(), 0, u64::MAX).count();
        }
    }
}

#[test]
fn rejects_blocks_that_do_not_link() {
    let mut c = covering([5, 6, 8]);
    // Same height, other hash: at an edge and inside.
    conflict(
        &mut c,
        Link {
            hash: hash(99),
            ..link(5)
        },
    );
    conflict(
        &mut c,
        Link {
            hash: hash(99),
            ..link(6)
        },
    );
    // Neighbor above, neighbor below, and one side of a join.
    conflict(
        &mut c,
        Link {
            parent_hash: hash(99),
            ..link(9)
        },
    );
    conflict(
        &mut c,
        Link {
            hash: hash(99),
            ..link(4)
        },
    );
    conflict(
        &mut c,
        Link {
            hash: hash(99),
            ..link(7)
        },
    );
    conflict(
        &mut c,
        Link {
            parent_hash: hash(99),
            ..link(7)
        },
    );
    assert!(c.insert(link(7), |h| Ok(hash(h))).unwrap());
    assert_eq!(c.heights(), [(5, 8)]);
}

#[test]
fn store_errors_pass_through() {
    let mut c = covering([5]);
    let got = c.insert(link(5), |_| Err(Error::Storage("disk".into())));
    assert!(matches!(got, Err(Error::Storage(_))));
}

#[test]
fn heights_at_the_limits() {
    let c = covering([0, u64::MAX]);
    let all: Vec<_> = gaps(&c.heights(), 0, u64::MAX).collect();
    assert_eq!(all, [(1, u64::MAX - 1)]);
    assert_eq!(covering([0, 1, u64::MAX - 1, u64::MAX]).heights().len(), 2);
    assert!(matches!(
        require(&[(3, 4)], 2, 9),
        Err(Error::NotCovered { from: 2, to: 2 })
    ));
}

#[test]
fn decode_rejects_ranges_that_are_not_separate() {
    let range = |from, to| Range {
        from,
        to,
        parent_hash: [0; 32],
        hash: [0; 32],
    };
    for bad in [
        vec![range(2, 1)],
        vec![range(1, 2), range(3, 4)],
        vec![range(5, 6), range(1, 2)],
        vec![range(1, 5), range(3, 9)],
    ] {
        assert_eq!(
            Coverage::decode(&Coverage(bad).encode()),
            Err(DecodeError::Coverage)
        );
    }
}
