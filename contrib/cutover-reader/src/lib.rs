use std::io::{BufRead, Read};

use anyhow::{anyhow, bail, ensure, Context, Result};
use base64::{engine::general_purpose::STANDARD, Engine};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

/// Maximum size of one JSONL record in bytes, including the final LF.
pub const MAX_LINE_BYTES: usize = 64 * 1024 * 1024;

#[derive(Debug, PartialEq, Eq, Serialize)]
pub struct Summary {
    pub height: u64,
    pub entries: u64,
    pub sha256: String,
}

pub struct Entry<'a> {
    pub store: &'a str,
    pub key: &'a [u8],
    pub value: &'a [u8],
}

#[derive(Deserialize)]
#[serde(rename_all = "lowercase")]
enum RecordKind {
    Header,
    Entry,
    Footer,
}

#[derive(Deserialize)]
struct Tag {
    #[serde(rename = "type")]
    kind: RecordKind,
}

enum Record {
    Header(HeaderRecord),
    Entry(EntryRecord),
    Footer(FooterRecord),
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct HeaderRecord {
    #[serde(rename = "type")]
    _kind: RecordKind,
    version: u64,
    height: u64,
    stores: Vec<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct EntryRecord {
    #[serde(rename = "type")]
    _kind: RecordKind,
    store: String,
    key: String,
    value: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct FooterRecord {
    #[serde(rename = "type")]
    _kind: RecordKind,
    entries: u64,
    sha256: String,
}

/// Read and validate a v1 export, visiting each decoded entry in wire order.
///
/// The callback sees entries before the footer is verified. Commit any effects
/// that require a valid export only after this function returns success.
pub fn read_export(
    mut input: impl BufRead,
    mut on_entry: impl FnMut(Entry<'_>) -> Result<()>,
) -> Result<Summary> {
    let mut line = Vec::new();
    let Some(Record::Header(HeaderRecord {
        version,
        height,
        stores,
        ..
    })) = read_record(&mut input, &mut line)?
    else {
        bail!("expected header as the first record");
    };
    ensure!(version == 1, "unsupported export version {version}");
    ensure!(height > 0, "height must be positive");
    ensure!(
        stores.iter().all(|store| !store.is_empty())
            && stores.windows(2).all(|s| s[0] < s[1]),
        "header stores must be non-empty and strictly sorted by UTF-8 bytes"
    );

    let mut digest = Sha256::new();
    digest.update(&line);
    let mut entries = 0u64;
    let mut previous: Option<(usize, Vec<u8>)> = None;
    loop {
        let record = read_record(&mut input, &mut line)?
            .ok_or_else(|| anyhow!("missing footer"))?;
        match record {
            Record::Entry(EntryRecord {
                store, key, value, ..
            }) => {
                entries =
                    entries.checked_add(1).context("entry count overflow")?;
                let store_index =
                    stores.binary_search(&store).map_err(|_| {
                        anyhow!(
                            "entry {entries} uses undeclared store {store:?}"
                        )
                    })?;
                let key = STANDARD.decode(key).with_context(|| {
                    format!("invalid base64 key at entry {entries}")
                })?;
                if let Some((previous_store, previous_key)) = &previous {
                    ensure!(
                        (*previous_store, previous_key.as_slice()) < (store_index, key.as_slice()),
                        "entries must be strictly sorted by store and raw key at entry {entries}"
                    );
                }
                let value = STANDARD.decode(value).with_context(|| {
                    format!("invalid base64 value at entry {entries}")
                })?;
                digest.update(&line);
                on_entry(Entry {
                    store: &stores[store_index],
                    key: &key,
                    value: &value,
                })
                .with_context(|| {
                    format!("entry callback failed at entry {entries}")
                })?;
                previous = Some((store_index, key));
            }
            Record::Footer(FooterRecord {
                entries: expected_entries,
                sha256: expected_sha256,
                ..
            }) => {
                ensure!(
                    expected_entries == entries,
                    "footer count mismatch: expected {expected_entries}, read {entries}"
                );
                let sha256 = format!("{:x}", digest.finalize());
                ensure!(expected_sha256 == sha256, "footer SHA-256 mismatch");
                ensure!(
                    input
                        .fill_buf()
                        .context("checking EOF after footer")?
                        .is_empty(),
                    "trailing bytes after footer"
                );
                return Ok(Summary {
                    height,
                    entries,
                    sha256,
                });
            }
            Record::Header(_) => {
                bail!("unexpected header after the first record")
            }
        }
    }
}

fn read_record(
    input: &mut impl BufRead,
    line: &mut Vec<u8>,
) -> Result<Option<Record>> {
    line.clear();
    let bytes_read = input
        .take(MAX_LINE_BYTES as u64)
        .read_until(b'\n', line)
        .context("reading export record")?;
    if bytes_read == 0 {
        return Ok(None);
    }
    if line.last() != Some(&b'\n') {
        ensure!(
            bytes_read < MAX_LINE_BYTES,
            "export record exceeds {MAX_LINE_BYTES} bytes including newline"
        );
        bail!("export record is missing its final newline");
    }
    let json =
        std::str::from_utf8(line).context("export record is not UTF-8")?;
    ensure!(
        json.trim_ascii_start().starts_with('{'),
        "invalid export record: expected a JSON object"
    );
    // Read the tag first so unrecognized fields never build a JSON tree.
    let tag: Tag =
        serde_json::from_str(json).context("invalid export record")?;
    let record = match tag.kind {
        RecordKind::Header => serde_json::from_str(json).map(Record::Header),
        RecordKind::Entry => serde_json::from_str(json).map(Record::Entry),
        RecordKind::Footer => serde_json::from_str(json).map(Record::Footer),
    }
    .context("invalid export record")?;
    Ok(Some(record))
}
