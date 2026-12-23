//! Compression of rows with a built-in zstd dictionary.
//!
//! Rows are a few kilobytes and look alike, so most of the saving comes from
//! `dict-v2.bin`. zstd's dictionary builder made it from the rows of 340 public
//! mainnet blocks at heights 123,457 to 52,941,111. Stored rows need it to
//! decode: never change the file. A better one gets a new version byte.

use std::borrow::Cow;
use std::cell::RefCell;
use std::sync::LazyLock;

use zstd::bulk::{Compressor, Decompressor};
use zstd::dict::{DecoderDictionary, EncoderDictionary};

use crate::wire::{DecodeError, Result};

const VERSION: u8 = 2;
/// Larger rows stay uncompressed, so a decoder can refuse a frame that claims
/// more.
const MAX: usize = 64 << 20;

static DICT: &[u8] = include_bytes!("dict-v2.bin");
static ENCODER: LazyLock<EncoderDictionary> = LazyLock::new(|| EncoderDictionary::copy(DICT, 3));
static DECODER: LazyLock<DecoderDictionary> = LazyLock::new(|| DecoderDictionary::copy(DICT));

thread_local! {
    static COMPRESSOR: RefCell<Compressor<'static>> = RefCell::new(
        Compressor::with_prepared_dictionary(&ENCODER).expect("built-in dictionary"),
    );
    static DECOMPRESSOR: RefCell<Decompressor<'static>> = RefCell::new(
        Decompressor::with_prepared_dictionary(&DECODER).expect("built-in dictionary"),
    );
}

/// Compresses a row, or returns it unchanged when that saves nothing.
pub(crate) fn pack(plain: Vec<u8>) -> Vec<u8> {
    if plain.len() > MAX {
        return plain;
    }
    match COMPRESSOR.with_borrow_mut(|c| c.compress(&plain)) {
        Ok(frame) if frame.len() + 1 < plain.len() => [&[VERSION], &frame[..]].concat(),
        _ => plain,
    }
}

/// Undoes `pack`. Rows that are not compressed pass through.
pub(crate) fn unpack(bytes: &[u8]) -> Result<Cow<'_, [u8]>> {
    let Some((&VERSION, frame)) = bytes.split_first() else {
        return Ok(bytes.into());
    };
    let len = match zstd::zstd_safe::get_frame_content_size(frame) {
        Ok(Some(n)) if n <= MAX as u64 => n as usize,
        _ => return Err(DecodeError::Compressed),
    };
    DECOMPRESSOR
        .with_borrow_mut(|d| d.decompress(frame, len))
        .map(Cow::Owned)
        .map_err(|_| DecodeError::Compressed)
}
