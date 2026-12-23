use std::fs;
use std::path::Path;

use clap::CommandFactory;
use serde_json::Value;

use super::{accept_go_flags, run, Cli};
use crate::io::Io;

pub fn nibiru(args: &[String], stdin: &str) -> (u8, String, String) {
    let (mut out, mut err) = (vec![], vec![]);
    let mut io =
        Io { input: &mut stdin.as_bytes(), out: &mut out, err: &mut err, terminal: false };
    let code = run(std::iter::once("nibiru").chain(args.iter().map(|a| &**a)).map(Into::into), &mut io);
    (code, String::from_utf8(out).unwrap(), String::from_utf8(err).unwrap())
}

fn copy(from: &Path, to: &Path) {
    fs::create_dir_all(to).unwrap();
    for entry in fs::read_dir(from).unwrap() {
        let entry = entry.unwrap();
        let to = to.join(entry.file_name());
        if entry.file_type().unwrap().is_dir() {
            copy(&entry.path(), &to);
        } else {
            fs::copy(entry.path(), to).unwrap();
        }
    }
}

#[test]
fn commands_are_well_formed() {
    accept_go_flags(Cli::command()).debug_assert();
}

/// Go's libraries word these in their own way.
const OTHER_WORDS: &[&str] = &["decoding bech32 failed", "invalid argument"];

/// Runs the commands that `testdata/record.py` ran with the Go client, on the
/// keyrings that Go made.
#[test]
fn prints_what_the_go_client_prints() {
    let data = Path::new(env!("CARGO_MANIFEST_DIR")).join("testdata");
    let dir = tempfile::tempdir().unwrap();
    let home = dir.path().join("home");
    copy(&data.join("home"), &home);
    let root = dir.path().to_str().unwrap();
    let cases: Vec<Value> =
        serde_json::from_str(&fs::read_to_string(data.join("offline.json")).unwrap()).unwrap();
    let mut failed = 0;
    for case in &cases {
        if let Some(name) = case["file"].as_str() {
            fs::write(dir.path().join(name), case["text"].as_str().unwrap()).unwrap();
            continue;
        }
        let args = case["args"].as_array().unwrap().iter();
        let mut args: Vec<String> =
            args.map(|a| a.as_str().unwrap().replace("{dir}", root)).collect();
        let shown = args.join(" ");
        args.extend(["--home".into(), home.to_str().unwrap().into()]);
        let (code, out, err) = nibiru(&args, case["stdin"].as_str().unwrap_or_default());
        let out = out.replace(root, "{dir}");
        if let Some(name) = case["save"].as_str() {
            fs::write(dir.path().join(name), &out).unwrap();
        }
        let want_err = case["err"].as_str().unwrap_or_default();
        let err = if code == 0 { "" } else { err.lines().next().unwrap_or_default() };
        let same_err = err == want_err
            || (!err.is_empty() && OTHER_WORDS.iter().any(|w| want_err.contains(w)));
        if u64::from(code) != case["code"] || out != case["out"] || !same_err {
            failed += 1;
            eprintln!(
                "== {shown}\n got {code} {out:?} {err}\nwant {} {} {want_err}",
                case["code"], case["out"]
            );
        }
    }
    assert!(!cases.is_empty() && failed == 0, "{failed} of {} differ", cases.len());
}
