use nibiru_node_types::{KvRead, Record};

/// SplitMix64, so that a failing case reproduces from its seed.
pub struct Rng(pub u64);

impl Rng {
    pub fn below(&mut self, n: usize) -> usize {
        self.0 = self.0.wrapping_add(0x9E37_79B9_7F4A_7C15);
        let mut z = self.0;
        z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
        ((z ^ (z >> 31)) % n as u64) as usize
    }

    /// Up to `max` bytes, biased to the bytes that key escaping treats
    /// specially so that collisions and shared prefixes are common.
    pub fn bytes(&mut self, max: usize) -> Vec<u8> {
        let len = self.below(max + 1);
        (0..len)
            .map(|_| [0x00, 0x01, b'a', 0xFF][self.below(4)])
            .collect()
    }
}

pub fn collect(
    r: &dyn KvRead,
    start: Option<&[u8]>,
    end: Option<&[u8]>,
    reverse: bool,
) -> Vec<Record> {
    r.range(start, end, reverse)
        .unwrap()
        .map(|r| r.unwrap())
        .collect()
}

/// Compares every record, both directions, and random reads and ranges.
pub fn assert_same(
    got: &dyn KvRead,
    want: &dyn KvRead,
    rng: &mut Rng,
    max_key: usize,
) {
    for reverse in [false, true] {
        assert_eq!(
            collect(got, None, None, reverse),
            collect(want, None, None, reverse)
        );
        let (a, b) = (rng.bytes(max_key), rng.bytes(max_key));
        for (start, end) in [
            (Some(&a[..]), Some(&b[..])),
            (Some(&a[..]), None),
            (None, Some(&b[..])),
        ] {
            assert_eq!(
                collect(got, start, end, reverse),
                collect(want, start, end, reverse),
                "{start:?}..{end:?} reverse={reverse}"
            );
        }
        assert_eq!(got.get(&a).unwrap(), want.get(&a).unwrap());
    }
}
