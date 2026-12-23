use super::*;
use std::process::{Command, Stdio};

fn addr(n: u32) -> NetAddress {
    let mut id = [0; 20];
    id[..4].copy_from_slice(&n.to_be_bytes());
    // Spread over many networks, all of them public.
    let ip =
        Ipv4Addr::from(0x1000_0000 + n.wrapping_mul(0x0001_2345) % 0x4000_0000);
    NetAddress {
        id: NodeId(id),
        ip: ip.into(),
        port: 26656,
    }
}

fn temp(name: &str) -> PathBuf {
    std::env::temp_dir()
        .join(format!("bft-pex-{}-{name}.json", std::process::id()))
}

fn book(name: &str) -> AddrBook {
    let ours = NodeId([0xff; 20]);
    AddrBook::open(temp(name), true, ours, HashSet::from([NodeId([0xee; 20])]))
        .unwrap()
}

fn check(book: &AddrBook) {
    let state = book.state();
    let mut refs = 0;
    for (id, known) in &state.known {
        assert_eq!(*id, known.addr.id);
        let max = if known.bucket_type == OLD {
            1
        } else {
            MAX_NEW_BUCKETS_PER_ADDRESS
        };
        assert!((1..=max).contains(&known.buckets.len()));
        let buckets = if known.bucket_type == OLD {
            &state.old
        } else {
            &state.new
        };
        assert!(known.buckets.iter().all(|i| buckets[*i].contains(id)));
        refs += known.buckets.len();
    }
    let all = state.new.iter().chain(&state.old);
    assert!(all.clone().all(|b| b.len() <= BUCKET_SIZE));
    assert_eq!(all.map(Vec::len).sum::<usize>(), refs);
}

#[test]
fn stays_consistent_when_it_overflows() {
    let book = book("overflow");
    // One source reaches at most 32 buckets.
    for n in 0..10_000 {
        book.add(addr(n), addr(1)).unwrap();
    }
    check(&book);
    assert!(book.len() <= 32 * BUCKET_SIZE, "{}", book.len());
    // Other sources add more, also for addresses already known.
    for n in 0..20_000 {
        book.add(addr(n % 7_000), addr(n)).unwrap();
        if n % 3 == 0 {
            book.mark_good(&addr(n).id);
        }
        if n % 50 == 0 {
            book.remove(&addr(n / 2).id);
        }
    }
    check(&book);
    assert!(book.state().known.values().any(|k| k.buckets.len() > 1));
    assert!(book.state().count(OLD) > 1000);
}

#[test]
fn a_full_old_bucket_gives_its_oldest_address_back() {
    let book = book("demote");
    let mut n = 0;
    let full = loop {
        book.add(addr(n), addr(n)).unwrap();
        book.mark_good(&addr(n).id);
        n += 1;
        let state = book.state();
        if let Some(bucket) = state.old.iter().find(|b| b.len() == BUCKET_SIZE) {
            break bucket.clone();
        }
    };
    let oldest = full[0];
    let before = book.len();
    while book.is_good(&oldest) {
        book.add(addr(n), addr(n)).unwrap();
        book.mark_good(&addr(n).id);
        n += 1;
        assert!(n < 100_000);
    }
    check(&book);
    // It is a new address now, not lost.
    assert!(book.contains(&oldest));
    assert!(book.len() > before);
}

#[test]
fn refuses_addresses_it_should_not_share() {
    let book = book("refuse");
    let with_ip = |ip: &str| NetAddress {
        ip: ip.parse().unwrap(),
        ..addr(1)
    };
    let with_id = |b: u8| NetAddress {
        id: NodeId([b; 20]),
        ..addr(1)
    };
    assert_eq!(
        book.add(with_ip("0.0.0.0"), addr(2)),
        Err(AddError::Invalid)
    );
    assert_eq!(
        book.add(with_ip("10.0.0.1"), addr(2)),
        Err(AddError::Unroutable)
    );
    assert_eq!(book.add(with_id(0xff), addr(2)), Err(AddError::Ourselves));
    assert_eq!(book.add(with_id(0xee), addr(2)), Err(AddError::Private));
    assert_eq!(book.add(addr(1), with_id(0xee)), Err(AddError::Private));
    assert!(
        book.is_empty()
            && book.pick(50).is_none()
            && book.selection().is_empty()
    );
}

#[test]
fn a_known_good_node_keeps_its_ip() {
    let book = book("ip");
    book.add(addr(1), addr(2)).unwrap();
    book.mark_good(&addr(1).id);
    let moved = NetAddress {
        ip: "9.9.9.9".parse().unwrap(),
        ..addr(1)
    };
    for n in 0..100 {
        book.add(moved, addr(n)).unwrap();
    }
    assert_eq!(book.pick(0), Some(addr(1)));
}

#[test]
fn bans_end() {
    let book = book("ban");
    book.add(addr(1), addr(2)).unwrap();
    book.mark_good(&addr(1).id);
    book.ban(&addr(1).id, Duration::HOUR);
    book.ban(&addr(9).id, Duration::HOUR);
    book.reinstate();
    assert!(book.is_banned(&addr(1).id) && !book.is_banned(&addr(9).id));
    assert_eq!(book.add(addr(1), addr(2)), Err(AddError::Banned));
    assert!(book.is_empty());
    book.state()
        .banned
        .get_mut(&addr(1).id)
        .unwrap()
        .last_ban_time = never();
    book.reinstate();
    assert!(book.contains(&addr(1).id) && !book.is_banned(&addr(1).id));
    assert!(!book.is_good(&addr(1).id));
    check(&book);
}

/// The sizes and shares of `TestAddrBookGetSelectionWithBias`.
#[test]
fn selects_a_share_of_the_book() {
    for (known, want) in [(1, 1), (32, 32), (100, 32), (200, 46), (2000, 250)] {
        assert_eq!(selection_size(known), want);
    }
    let book = book("select");
    for n in 0..300 {
        book.add(addr(n), addr(n)).unwrap();
        if n < 150 {
            book.mark_good(&addr(n).id);
        }
    }
    let size = selection_size(book.len());
    assert_eq!(book.selection().len(), size);
    for (percent, want_new) in
        [(0, 0), (30, (size * 30 + 50) / 100), (100, size)]
    {
        let picked = book.selection_with_bias(percent);
        let unique: HashSet<_> = picked.iter().map(|a| a.id).collect();
        assert_eq!((picked.len(), unique.len()), (size, size));
        assert_eq!(
            picked.iter().filter(|a| !book.is_good(&a.id)).count(),
            want_new
        );
    }
    assert!((0..50).all(|_| book.is_good(&book.pick(0).unwrap().id)));
    assert!((0..50).all(|_| !book.is_good(&book.pick(100).unwrap().id)));
}

#[test]
fn expires_bad_addresses_first() {
    let now = OffsetDateTime::now_utc();
    let known = |idle: Duration,
                 worked: Option<Duration>,
                 attempts,
                 bucket_type| Known {
        addr: addr(1),
        src: addr(1),
        buckets: vec![0],
        attempts,
        bucket_type,
        last_attempt: now - idle,
        last_success: worked.map_or(never(), |ago| now - ago),
        last_ban_time: never(),
    };
    let (hour, month) = (Duration::HOUR, Duration::days(30));
    for (k, bad) in [
        (known(Duration::SECOND, None, 99, NEW), false),
        (known(hour, None, 2, NEW), false),
        (known(hour, None, 3, NEW), true),
        (known(hour, Some(hour), 99, NEW), false),
        (known(hour, Some(month), 9, NEW), false),
        (known(hour, Some(month), 10, NEW), true),
        (known(month, Some(month), 0, NEW), true),
        (known(month, None, 99, OLD), false),
    ] {
        assert_eq!(k.is_bad(now), bad, "{k:?}");
    }
}

/// Cases from `TestAddrBookGroupKey`.
#[test]
fn groups_networks_like_go() {
    let key = |ip: &str, strict| {
        group(
            &NetAddress {
                ip: ip.parse().unwrap(),
                ..addr(1)
            },
            strict,
        )
    };
    for (ip, want) in [
        ("12.1.2.3", "12.1.0.0"),
        ("173.1.2.3", "173.1.0.0"),
        ("2002:0c01:0203::", "12.1.0.0"),
        ("2001:0:1234::f3fe:fdfc", "12.1.0.0"),
        ("64:ff9b::0c01:0203", "12.1.0.0"),
        ("::ffff:0:0c01:0203", "12.1.0.0"),
        ("fd87:d87e:eb43:1234::5678", "tor:2"),
        ("fd87:d87e:eb43:1345::6789", "tor:3"),
        ("2602:100::1234", "2602:100::"),
        ("2001:470:1f10:a1::2", "2001:470:1000::"),
    ] {
        assert_eq!(key(ip, false), want, "{ip}");
    }
    for ip in ["127.0.0.1", "::1", "0.1.2.3"] {
        assert_eq!(key(ip, true), "local", "{ip}");
    }
    for ip in [
        "255.255.255.255",
        "10.1.2.3",
        "2001:db8::1",
        "fc00::1",
        "fe80::1",
    ] {
        assert_eq!(key(ip, true), "unroutable", "{ip}");
    }
}

/// Go loads our file, saves it, and we load that: nothing changes.
#[test]
fn shares_its_file_with_go() {
    let ours = book("file");
    for n in 0..500 {
        ours.add(addr(n), addr(n / 9)).unwrap();
        if n % 4 == 0 {
            ours.mark_good(&addr(n).id);
        }
        if n % 5 == 0 {
            ours.mark_attempt(&addr(n).id);
        }
    }
    ours.save().unwrap();
    let out = Command::new("go")
        .args([
            "run",
            "./node/crates/bft-pex/testdata/gopex",
            "-resave",
            "-book",
        ])
        .arg(temp("file"))
        .current_dir(concat!(env!("CARGO_MANIFEST_DIR"), "/../../.."))
        .stdin(Stdio::null())
        .output()
        .expect("this test needs `go`");
    assert!(
        out.status.success(),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    assert_eq!(
        String::from_utf8_lossy(&out.stdout),
        "500 addresses, 125 good\n"
    );

    let theirs = book("file");
    std::fs::remove_file(temp("file")).unwrap();
    check(&theirs);
    assert_eq!(theirs.state().key, ours.state().key);
    assert_eq!(theirs.state().known, ours.state().known);
}

#[test]
fn reports_a_damaged_file() {
    let path = temp("damaged");
    for text in ["", "{}", r#"{"key":"a","addrs":[{}]}"#] {
        std::fs::write(&path, text).unwrap();
        let opened =
            AddrBook::open(path.clone(), true, NodeId([1; 20]), HashSet::new());
        assert!(opened.is_err(), "{text}");
    }
    std::fs::remove_file(path).unwrap();
}
