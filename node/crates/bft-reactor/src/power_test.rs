//! Cuts the power before every sync while a validator decides a block, and
//! starts it again from what was synced: its log, its signer and its store.
//!
//! This test binary has its own `fsync` and `fdatasync`, which the standard
//! library and the store call. They sync, and then keep a copy of the file or
//! directory as it is on disk from then on. Everything else is lost.

use std::collections::{BTreeMap, HashMap};
use std::ffi::{c_int, OsString};
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::atomic::Ordering;
use std::sync::MutexGuard;
use std::time::SystemTime;

use nibiru_bft_state::{handshake, Genesis};

use super::*;

/// Numbers are used again after a file is gone, so also when it was made.
type FileId = (u64, Option<SystemTime>);

#[derive(Clone, Default)]
struct Image {
    files: HashMap<FileId, Arc<Vec<u8>>>,
    /// What is in each directory, and whether that is a directory too.
    directories: HashMap<FileId, BTreeMap<OsString, (FileId, bool)>>,
}

impl Image {
    fn sync_file(&mut self, id: FileId, path: &Path) {
        self.files.insert(id, Arc::new(fs::read(path).unwrap()));
    }

    fn sync_directory(&mut self, id: FileId, path: &Path) {
        let entries = fs::read_dir(path).unwrap().map(|entry| {
            let entry = entry.unwrap();
            let meta = entry.metadata().unwrap();
            (entry.file_name(), (file_id(&meta), meta.is_dir()))
        });
        self.directories.insert(id, entries.collect());
    }

    fn sync_all(&mut self, path: &Path) {
        let meta = fs::metadata(path).unwrap();
        if !meta.is_dir() {
            return self.sync_file(file_id(&meta), path);
        }
        self.sync_directory(file_id(&meta), path);
        for entry in fs::read_dir(path).unwrap() {
            self.sync_all(&entry.unwrap().path());
        }
    }

    /// Writes the directory `id` to `to`, which exists. A file that was never
    /// synced is empty.
    fn write(&self, id: &FileId, to: &Path) {
        for (name, (id, is_dir)) in
            self.directories.get(id).into_iter().flatten()
        {
            let to = to.join(name);
            if *is_dir {
                fs::create_dir(&to).unwrap();
                self.write(id, &to);
            } else {
                let data = self.files.get(id).cloned().unwrap_or_default();
                fs::write(&to, &*data).unwrap();
            }
        }
    }
}

fn file_id(meta: &fs::Metadata) -> FileId {
    use std::os::unix::fs::MetadataExt;
    (meta.ino(), meta.created().ok())
}

/// What others could know of our validator, and what it had signed.
#[derive(Clone, Copy, Debug, Default)]
struct Seen {
    precommit: bool,
    committed: bool,
    signed: usize,
}

type Look = Box<dyn Fn() -> Seen + Send>;

struct Disk {
    root: PathBuf,
    id: FileId,
    synced: Image,
    /// Cuts the power before each sync once this is there.
    look: Option<Look>,
    cuts: Vec<(Image, Seen)>,
}

static DISKS: Mutex<Vec<Disk>> = Mutex::new(Vec::new());

fn disks() -> MutexGuard<'static, Vec<Disk>> {
    DISKS.lock().unwrap_or_else(|e| e.into_inner())
}

impl Disk {
    /// Follows what is synced in `root`. What is there already is synced.
    fn follow(root: &Path) {
        let root = root.canonicalize().unwrap();
        let mut synced = Image::default();
        synced.sync_all(&root);
        disks().push(Self {
            id: file_id(&fs::metadata(&root).unwrap()),
            root,
            synced,
            look: None,
            cuts: vec![],
        });
    }

    fn cut(&mut self) {
        if let Some(look) = &self.look {
            self.cuts.push((self.synced.clone(), look()));
        }
    }
}

fn sync(fd: c_int, call: libc::c_long) -> c_int {
    let link = PathBuf::from(format!("/proc/self/fd/{fd}"));
    let path = fs::read_link(&link).unwrap_or_default();
    let mut disks = disks();
    let disk = disks.iter_mut().find(|disk| path.starts_with(&disk.root));
    // SAFETY: both calls take a file descriptor and no pointer. The kernel
    // refuses one that is not open.
    let real = || unsafe { libc::syscall(call, fd) as c_int };
    let Some(disk) = disk else {
        drop(disks);
        return real();
    };
    disk.cut();
    let result = real();
    if result == 0 {
        let meta = fs::metadata(&link).unwrap();
        if meta.is_dir() {
            disk.synced.sync_directory(file_id(&meta), &link);
        } else {
            disk.synced.sync_file(file_id(&meta), &link);
        }
    }
    result
}

#[no_mangle]
extern "C" fn fsync(fd: c_int) -> c_int {
    sync(fd, libc::SYS_fsync)
}

#[no_mangle]
extern "C" fn fdatasync(fd: c_int) -> c_int {
    sync(fd, libc::SYS_fdatasync)
}

/// The images of a validator's disk at every cut while it decides block 1, with
/// what others had seen by then. The last one is after the block.
fn decide_a_block(
    net: &Four,
    signed: &Signed,
    with_claim: bool,
) -> (BlockId, FileId, Vec<(Image, Seen)>) {
    let root = net.homes[0].path().canonicalize().unwrap();
    let me = net.index(0);
    let change = |change: &mut dyn FnMut(&mut Disk)| {
        change(disks().iter_mut().find(|disk| disk.root == root).unwrap());
    };
    change(&mut |disk| disk.look = Some(Box::new(Seen::default)));
    let mut driver = start_first(net, signed, false);
    let state = driver.round_state.subscribe();
    let ours = signed.clone();
    let mut look: Option<Look> = Some(Box::new(move || {
        let rs = state.borrow();
        let committed = rs.height > 1;
        let precommits = rs.votes.precommits(0);
        Seen {
            precommit: committed
                || precommits.is_some_and(|v| v.votes()[me].is_some()),
            committed,
            signed: ours.lock().unwrap().len(),
        }
    }));
    change(&mut |disk| disk.look = look.take());

    let block = lock_first(&mut driver, net, with_claim);
    send_own(&mut driver);
    for by in [1, 2] {
        let vote = net.vote(by, VoteType::Precommit, 0, &block);
        driver.handle(vote).unwrap();
    }
    send_own(&mut driver);
    assert_eq!(driver.machine.round_state().height, 2);

    let mut taken = None;
    change(&mut |disk| {
        disk.cut();
        disk.look = None;
        taken = Some((disk.id, std::mem::take(&mut disk.cuts)));
    });
    let (id, cuts) = taken.unwrap();
    (block, id, cuts)
}

fn goes_on_after_a_power_cut(with_claim: bool) {
    use VoteType::Prevote;
    let homes = (0..4).map(|_| {
        let dir = Home::directory();
        Disk::follow(dir.path());
        Home::open(dir)
    });
    let mut net = Four::with(homes.collect());
    if second_proposer(&net) == 0 {
        net.homes.swap(0, 1);
    }
    // It would sync the log each time.
    let quiet = |home: &Home| home.app.noting.store(false, Ordering::Relaxed);
    net.homes.iter().for_each(quiet);
    let me = net.index(0);
    let (inputs, other) = rival(&net, &net.homes[second_proposer(&net)]);
    let signed = Signed::default();
    let (block, root, cuts) = decide_a_block(&net, &signed, with_claim);
    assert_ne!(other, block);
    let signed = signed.lock().unwrap().clone();
    let genesis = Genesis {
        state: net.state.clone(),
        app_state: Bytes::new(),
    };

    let (mut locks, mut commits) = (0, 0);
    for (n, (image, seen)) in cuts.iter().enumerate() {
        let case = format!(
            "cut {n} of {}, with a claim: {with_claim}, {seen:?}",
            cuts.len()
        );
        let dir = tempfile::tempdir().unwrap();
        image.write(&root, dir.path());
        let home = Home::open(dir);
        quiet(&home);
        let state = handshake(&*home.app, &home.store, &genesis).expect(&case);
        if seen.committed {
            commits += 1;
            assert_eq!(state.last_block_height, 1, "{case}: lost its block");
        }
        let signed = Signed::new(Mutex::new(signed[..seen.signed].to_vec()));
        let mut driver = start_signing(&home, &state, &signed, false);
        send_own(&mut driver);
        if state.last_block_height == 1 {
            assert_eq!(state.last_block_id, block, "{case}");
            assert_eq!(driver.machine.round_state().height, 2, "{case}");
            fire(&mut driver);
            signed_once(&signed, &case);
            continue;
        }

        // The others are in round 1 and have not agreed on anything.
        if driver.waits_for_round_0() {
            fire(&mut driver);
        }
        let nil = BlockId::default();
        for (by, id) in [(1, &other), (2, &nil), (3, &nil)] {
            driver.handle(net.vote(by, Prevote, 1, id)).unwrap();
        }
        for input in &inputs {
            driver.handle(input.clone()).unwrap();
        }
        send_own(&mut driver);
        assert_eq!(driver.machine.round_state().round, 1, "{case}");
        let ours = sent(&driver, me, Prevote, 1);
        assert!(ours.is_some(), "{case}: does not vote");
        if seen.precommit {
            locks += 1;
            assert_eq!(ours, Some(block.clone()), "{case}: left its block");
        }
        signed_once(&signed, &case);
    }
    println!(
        "{} cuts, {locks} with a lock, {commits} after the block",
        cuts.len()
    );
    assert!(locks > 0 && commits > 0);
}

#[test]
fn goes_on_after_a_power_cut_at_any_sync() {
    goes_on_after_a_power_cut(false);
    goes_on_after_a_power_cut(true);
}

fn on_disk<T>(root: &Path, work: impl FnOnce(&mut Disk) -> T) -> T {
    let root = root.canonicalize().unwrap();
    work(disks().iter_mut().find(|disk| disk.root == root).unwrap())
}

/// One validator votes twice while block 1 is decided. Once our state has that
/// block nothing reports the two votes again, so the evidence must be there.
#[test]
fn keeps_evidence_after_a_power_cut() {
    let homes = (0..4).map(|_| {
        let dir = Home::directory();
        Disk::follow(dir.path());
        Home::open(dir)
    });
    let net = Four::with(homes.collect());
    let home = &net.homes[0];
    for home in &net.homes {
        home.app.noting.store(false, Ordering::Relaxed);
    }
    let open = |root: &Path, store| {
        let path = root.join("evidence/db");
        nibiru_bft_evidence::Pool::open(&path, store).unwrap()
    };
    let evidence = Arc::new(open(home.path(), home.store.clone()));
    let mut parts = home.parts(false, Box::new(|_, _| {}));
    parts.evidence = evidence.clone();
    parts.executor = Arc::new(Executor::new(
        home.app.clone(),
        home.store.clone(),
        Arc::new(crate::testing::Pool),
        evidence,
        None,
    ));
    let (mut driver, _) =
        Driver::new(config(Duration::ZERO), net.state.clone(), parts).unwrap();
    driver.handle(Input::Start).unwrap();

    let look: Look = Box::new(Seen::default);
    on_disk(home.path(), |disk| disk.look = Some(look));
    let block = lock_first(&mut driver, &net, true);
    send_own(&mut driver);
    for by in [1, 2] {
        let vote = net.vote(by, VoteType::Precommit, 0, &block);
        driver.handle(vote).unwrap();
    }
    send_own(&mut driver);
    let (id, cuts) = on_disk(home.path(), |disk| {
        disk.cut();
        disk.look = None;
        (disk.id, std::mem::take(&mut disk.cuts))
    });

    let mut with_block = 0;
    for (n, (image, _)) in cuts.iter().enumerate() {
        let dir = tempfile::tempdir().unwrap();
        image.write(&id, dir.path());
        let store = Store::open(&dir.path().join("store/db")).unwrap();
        if store.state().unwrap().unwrap().last_block_height == 1 {
            with_block += 1;
            let evidence = open(dir.path(), Arc::new(store));
            let pending = evidence.pending(-1).0;
            assert_eq!(pending.len(), 1, "cut {n} of {}", cuts.len());
        }
    }
    assert!(with_block > 0);
}

#[test]
fn keeps_new_directories_after_a_power_cut() {
    let files: [(&str, fn(&Path)); 2] = [
        ("database", |path| drop(Store::open(path).unwrap())),
        ("log", |path| drop(Wal::open(path).unwrap())),
    ];
    for (name, create) in files {
        let root = tempfile::tempdir().unwrap();
        Disk::follow(root.path());
        create(&root.path().join("new/data/file"));
        let (id, synced) =
            on_disk(root.path(), |disk| (disk.id, disk.synced.clone()));
        let after = tempfile::tempdir().unwrap();
        synced.write(&id, after.path());
        let left = fs::metadata(after.path().join("new/data/file"));
        assert!(left.is_ok_and(|file| file.len() > 0), "the {name} is lost");
    }
}
