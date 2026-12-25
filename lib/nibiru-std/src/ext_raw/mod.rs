//! Read raw module storage via one or more bounded VM calls.
//!
//! Keys and encodings depend on the chain's storage layout. A typed helper
//! reads stored records, not computed amounts such as spendable balances.

use crate::cw::{Binary, CustomQuery, QuerierWrapper, StdResult};
use std::borrow::Cow;

mod records;
mod wire;
pub use records::*;
#[cfg(not(target_arch = "wasm32"))]
pub(crate) use wire::{mock_read, Handler};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(u8)]
pub enum Module {
    Bank = 1,
    Staking = 2,
    Slashing = 3,
}

/// Each key keeps its position even if decoding fails.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RawRead<T> {
    Value(T),
    Missing,
    DecodeError,
}

impl<T> RawRead<T> {
    pub fn is_value(&self) -> bool {
        matches!(self, Self::Value(_))
    }
    pub fn is_missing(&self) -> bool {
        matches!(self, Self::Missing)
    }
    pub fn is_err(&self) -> bool {
        matches!(self, Self::DecodeError)
    }

    /// Discards the distinction between a missing record and a rejected value.
    pub fn into_option(self) -> Option<T> {
        if let Self::Value(v) = self {
            Some(v)
        } else {
            None
        }
    }
}

/// An input shape determines its result type. The library handles framing.
pub trait ExtRawRequest {
    type Output: Default;
    #[doc(hidden)]
    fn count(&self) -> usize;
    #[doc(hidden)]
    fn key(&self, index: usize) -> StdResult<(Module, Cow<'_, [u8]>)>;
    #[doc(hidden)]
    fn push(&self, index: usize, value: Option<&[u8]>, out: &mut Self::Output);
}

impl<C: CustomQuery> QuerierWrapper<'_, C> {
    /// A single key returns optional bytes. Groups return vectors, and
    /// tuples of groups return tuples of their corresponding results.
    /// On any host or framing error the whole call returns an error.
    pub fn query_ext_raw<R: ExtRawRequest>(
        &self,
        request: R,
    ) -> StdResult<R::Output> {
        wire::read(&**self, &request)
    }
}

#[derive(Clone, Copy)]
pub struct ExtKey<'a> {
    module: Module,
    key: &'a [u8],
}

impl<'a> ExtKey<'a> {
    pub fn new(module: Module, key: &'a [u8]) -> Self {
        Self { module, key }
    }
}

impl ExtRawRequest for ExtKey<'_> {
    type Output = Option<Binary>;
    fn count(&self) -> usize {
        1
    }
    fn key(&self, _: usize) -> StdResult<(Module, Cow<'_, [u8]>)> {
        Ok((self.module, Cow::Borrowed(self.key)))
    }
    fn push(&self, _: usize, value: Option<&[u8]>, out: &mut Self::Output) {
        *out = value.map(Binary::from);
    }
}

pub struct ExtKeys<'a, K> {
    module: Module,
    keys: &'a [K],
}

impl<'a, K: AsRef<[u8]>> ExtKeys<'a, K> {
    pub fn new(module: Module, keys: &'a [K]) -> Self {
        Self { module, keys }
    }
}

impl<K: AsRef<[u8]>> ExtRawRequest for ExtKeys<'_, K> {
    type Output = Vec<Option<Binary>>;
    fn count(&self) -> usize {
        self.keys.len()
    }
    fn key(&self, i: usize) -> StdResult<(Module, Cow<'_, [u8]>)> {
        Ok((self.module, Cow::Borrowed(self.keys[i].as_ref())))
    }
    fn push(&self, _: usize, value: Option<&[u8]>, out: &mut Self::Output) {
        out.push(value.map(Binary::from));
    }
}

// Dispatch by the key's position, including when the host splits a group.
macro_rules! tuple {
    ($($i:tt $T:ident),+) => {
        impl<$($T: ExtRawRequest),+> ExtRawRequest for ($($T,)+) {
            type Output = ($($T::Output,)+);
            fn count(&self) -> usize { 0 $(+ self.$i.count())+ }
            fn key(&self, index: usize) -> StdResult<(Module, Cow<'_, [u8]>)> {
                $(if index < self.$i.count() { return self.$i.key(index); }
                let index = index - self.$i.count();)+
                unreachable!("invalid module query index {}", index)
            }
            fn push(&self, index: usize, value: Option<&[u8]>, out: &mut Self::Output) {
                $(if index < self.$i.count() { return self.$i.push(index, value, &mut out.$i); }
                let index = index - self.$i.count();)+
                unreachable!("invalid module query index {}", index)
            }
        }
    }
}

tuple!(0 A, 1 B);
tuple!(0 A, 1 B, 2 C);
tuple!(0 A, 1 B, 2 C, 3 D);
tuple!(0 A, 1 B, 2 C, 3 D, 4 E);
tuple!(0 A, 1 B, 2 C, 3 D, 4 E, 5 F);
tuple!(0 A, 1 B, 2 C, 3 D, 4 E, 5 F, 6 G);
tuple!(0 A, 1 B, 2 C, 3 D, 4 E, 5 F, 6 G, 7 H);

#[cfg(test)]
mod tests;
