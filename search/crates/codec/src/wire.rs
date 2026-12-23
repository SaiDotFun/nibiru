//! Primitive values: LEB128 integers, byte strings and repeated strings.

use std::collections::HashMap;

/// Strings up to this length can be referenced again in the same record. The
/// limit bounds how much memory one byte of input can expand to.
const MAX_SHARED: usize = 128;

#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
pub enum DecodeError {
    #[error("record ends early")]
    Truncated,
    #[error("unknown record version {0}")]
    Version(u8),
    #[error("integer out of range")]
    Integer,
    #[error("string is not UTF-8")]
    Utf8,
    #[error("reference to a string not seen yet")]
    Reference,
    #[error("bytes left after the record")]
    Trailing,
    #[error("coverage ranges are out of order")]
    Coverage,
}

impl From<DecodeError> for nibiru_search_types::Error {
    fn from(e: DecodeError) -> Self {
        Self::Storage(format!("decode record: {e}"))
    }
}

pub(crate) type Result<T> = std::result::Result<T, DecodeError>;

pub(crate) struct Writer<'a> {
    pub out: Vec<u8>,
    shared: HashMap<&'a str, u64>,
}

impl<'a> Writer<'a> {
    pub fn new(version: u8) -> Self {
        Self {
            out: vec![version],
            shared: HashMap::new(),
        }
    }

    pub fn uint(&mut self, mut v: u64) {
        while v >= 0x80 {
            self.out.push(v as u8 | 0x80);
            v >>= 7;
        }
        self.out.push(v as u8);
    }

    /// Zigzag, so small negative numbers stay short.
    pub fn int(&mut self, v: i64) {
        self.uint(((v << 1) ^ (v >> 63)) as u64);
    }

    pub fn bytes(&mut self, v: &[u8]) {
        self.uint(v.len() as u64);
        self.out.extend_from_slice(v);
    }

    /// Writes `length * 2` and the text, or `number * 2 + 1` for a string
    /// already written in this record.
    pub fn string(&mut self, s: &'a str) {
        if let Some(n) = self.shared.get(s) {
            return self.uint(n << 1 | 1);
        }
        if s.len() <= MAX_SHARED {
            self.shared.insert(s, self.shared.len() as u64);
        }
        self.uint((s.len() as u64) << 1);
        self.out.extend_from_slice(s.as_bytes());
    }
}

pub(crate) struct Reader<'a> {
    rest: &'a [u8],
    shared: Vec<&'a str>,
}

impl<'a> Reader<'a> {
    pub fn new(bytes: &'a [u8], version: u8) -> Result<Self> {
        match bytes.split_first() {
            None => Err(DecodeError::Truncated),
            Some((v, rest)) if *v == version => Ok(Self {
                rest,
                shared: Vec::new(),
            }),
            Some((v, _)) => Err(DecodeError::Version(*v)),
        }
    }

    pub fn finish(self) -> Result<()> {
        if self.rest.is_empty() {
            Ok(())
        } else {
            Err(DecodeError::Trailing)
        }
    }

    pub fn byte(&mut self) -> Result<u8> {
        let (b, rest) = self.rest.split_first().ok_or(DecodeError::Truncated)?;
        self.rest = rest;
        Ok(*b)
    }

    pub fn uint(&mut self) -> Result<u64> {
        let mut v = 0;
        for shift in (0..64).step_by(7) {
            let b = self.byte()?;
            // The tenth byte holds the last bit of a u64.
            if shift == 63 && b > 1 {
                break;
            }
            v |= u64::from(b & 0x7f) << shift;
            if b < 0x80 {
                return Ok(v);
            }
        }
        Err(DecodeError::Integer)
    }

    pub fn u32(&mut self) -> Result<u32> {
        self.uint()?.try_into().map_err(|_| DecodeError::Integer)
    }

    pub fn int(&mut self) -> Result<i64> {
        let v = self.uint()?;
        Ok((v >> 1) as i64 ^ -((v & 1) as i64))
    }

    pub fn array<const N: usize>(&mut self) -> Result<[u8; N]> {
        let (a, rest) = self
            .rest
            .split_first_chunk()
            .ok_or(DecodeError::Truncated)?;
        self.rest = rest;
        Ok(*a)
    }

    fn take(&mut self, len: u64) -> Result<&'a [u8]> {
        let len = usize::try_from(len).map_err(|_| DecodeError::Truncated)?;
        let (v, rest) = self
            .rest
            .split_at_checked(len)
            .ok_or(DecodeError::Truncated)?;
        self.rest = rest;
        Ok(v)
    }

    pub fn bytes(&mut self) -> Result<&'a [u8]> {
        let len = self.uint()?;
        self.take(len)
    }

    pub fn string(&mut self) -> Result<String> {
        let n = self.uint()?;
        if n & 1 == 1 {
            let s = usize::try_from(n >> 1)
                .ok()
                .and_then(|i| self.shared.get(i));
            return s.map(|s| s.to_string()).ok_or(DecodeError::Reference);
        }
        let s = std::str::from_utf8(self.take(n >> 1)?)
            .map_err(|_| DecodeError::Utf8)?;
        if s.len() <= MAX_SHARED {
            self.shared.push(s);
        }
        Ok(s.to_string())
    }
}
