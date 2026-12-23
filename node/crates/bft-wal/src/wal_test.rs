use std::fs;

use nibiru_bft_types::proto::Duration;

use super::*;
use crate::{Error, Message};

/// The consensus log of a Go validator, from genesis on.
const GO_LOG: &[u8] = include_bytes!("../../bft/testdata/chain/wal");

fn read_all(mut reader: Reader) -> (Vec<Entry>, Option<Error>) {
    let mut entries = Vec::new();
    loop {
        match reader.next_entry() {
            Ok(Some(entry)) => entries.push(entry),
            Ok(None) => return (entries, None),
            Err(e) => return (entries, Some(e)),
        }
    }
}

fn records(reader: Reader) -> Vec<Record> {
    let (entries, error) = read_all(reader);
    assert!(error.is_none(), "{error:?}");
    entries.into_iter().map(|e| e.record).collect()
}

fn timeout(height: i64) -> Record {
    let duration = Duration {
        seconds: 0,
        nanos: -5,
    };
    Record::Timeout {
        duration,
        height,
        round: 1,
        step: 3,
    }
}

#[test]
fn reads_and_writes_the_go_format() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("wal");
    fs::write(&path, GO_LOG).unwrap();
    let (entries, error) = read_all(Reader::new(vec![path.clone()]));
    assert!(error.is_none(), "{error:?}");
    let again: Vec<u8> =
        entries.iter().flat_map(|e| e.encode().unwrap()).collect();
    assert!(again == GO_LOG, "encodes to other bytes");

    let has = |f: fn(&Record) -> bool| entries.iter().any(|e| f(&e.record));
    assert!(has(|r| matches!(r, Record::RoundState { .. })));
    assert!(has(|r| matches!(r, Record::Timeout { .. })));
    for f in [
        |m: &Message| matches!(m, Message::Proposal(_)),
        |m: &Message| matches!(m, Message::BlockPart { .. }),
        |m: &Message| matches!(m, Message::Vote(_)),
    ] {
        assert!(entries.iter().any(
            |e| matches!(&e.record, Record::Message { message, .. } if f(message))
        ));
    }

    let mut wal = Wal::open(&path).unwrap();
    assert_eq!(fs::read(&path).unwrap(), GO_LOG, "opening changes nothing");
    let ends = entries
        .iter()
        .enumerate()
        .filter_map(|(i, e)| match e.record {
            Record::EndHeight(height) => Some((i, height)),
            _ => None,
        });
    for (i, height) in ends {
        let rest = wal.after_end_height(height).unwrap().unwrap();
        assert_eq!(read_all(rest).0, entries[i + 1..]);
    }
    assert!(wal.after_end_height(1000).unwrap().is_none());
}

/// Cuts the log at every byte. Everything that was complete survives, and the
/// log works again after at most one repair.
#[test]
fn recovers_from_a_crash_at_every_byte() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("wal");
    let written = [
        Record::EndHeight(0),
        timeout(1),
        Record::EndHeight(1),
        timeout(2),
    ];
    let encoded = written.clone().map(|record| {
        Entry {
            time: now(),
            record,
        }
        .encode()
        .unwrap()
    });
    let log = encoded.concat();
    for cut in 1..=log.len() {
        fs::write(&path, &log[..cut]).unwrap();
        let mut end = 0;
        let complete = encoded
            .iter()
            .take_while(|e| {
                end += e.len();
                end <= cut
            })
            .count();
        let clean =
            encoded[..complete].iter().map(Vec::len).sum::<usize>() == cut;

        let (entries, error) = read_all(Reader::new(vec![path.clone()]));
        assert_eq!(entries.len(), complete, "cut at {cut}");
        assert_eq!(error.is_none(), clean, "cut at {cut}: {error:?}");
        if !clean {
            repair(&path).unwrap();
            let saved = fs::read(dir.path().join("wal.CORRUPTED")).unwrap();
            assert_eq!(saved, log[..cut]);
        }
        let mut wal = Wal::open(&path).unwrap();
        wal.write_sync(Record::EndHeight(7)).unwrap();
        wal.write_sync(timeout(8)).unwrap();
        let rest = wal.after_end_height(7).unwrap().unwrap();
        assert_eq!(records(rest), [timeout(8)]);
        let all = records(Reader::new(vec![path.clone()]));
        // Cut in the first record, the log is empty and starts anew.
        let kept = &written[..complete.max(1)];
        let expected = [kept, &[Record::EndHeight(7), timeout(8)]].concat();
        assert_eq!(all, expected, "cut at {cut}");
    }
}

#[test]
fn finds_heights_across_files_and_behind_damage() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("data/wal");
    let mut wal = Wal::with_limits(path.clone(), 100, 1 << 20).unwrap();
    for height in 1..=30 {
        wal.write(timeout(height)).unwrap();
        wal.write_sync(Record::EndHeight(height)).unwrap();
    }
    assert!(old_files(&path).unwrap().len() > 5);
    let rest = wal.after_end_height(20).unwrap().unwrap();
    let expected: Vec<_> = (21..=30)
        .flat_map(|h| [timeout(h), Record::EndHeight(h)])
        .collect();
    assert_eq!(records(rest), expected);

    // Damage one byte in an old file: a search goes on behind it.
    let (_, old) = old_files(&path).unwrap()[2].clone();
    let mut data = fs::read(&old).unwrap();
    data[10] ^= 1;
    fs::write(&old, data).unwrap();
    assert!(wal.after_end_height(1).unwrap().is_some());
    assert!(wal.after_end_height(30).unwrap().is_some());

    // Reopening continues the numbering and adds no new start.
    drop(wal);
    let mut wal = Wal::with_limits(path.clone(), 100, 2000).unwrap();
    let last = old_files(&path).unwrap().last().unwrap().0;
    for height in 31..=200 {
        wal.write(timeout(height)).unwrap();
        wal.write_sync(Record::EndHeight(height)).unwrap();
    }
    let files = old_files(&path).unwrap();
    assert!(files.last().unwrap().0 > last && files[0].0 > 0);
    let total: u64 = files
        .iter()
        .map(|(_, f)| fs::metadata(f).unwrap().len())
        .sum();
    assert!(total <= 2000, "{total} bytes");
    assert!(wal.after_end_height(1).unwrap().is_none());
    assert!(wal.after_end_height(200).unwrap().is_some());
}

#[test]
fn refuses_a_record_that_no_reader_accepts() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("wal");
    let mut wal = Wal::open(&path).unwrap();
    let step = "x".repeat(MAX_RECORD);
    let record = Record::RoundState {
        height: 1,
        round: 0,
        step,
    };
    assert!(matches!(wal.write(record), Err(Error::TooLarge(_))));
    wal.write_sync(timeout(1)).unwrap();
    let all = records(Reader::new(vec![path]));
    assert_eq!(all, [Record::EndHeight(0), timeout(1)]);
}
