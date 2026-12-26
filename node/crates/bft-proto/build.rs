//! Generates every message in `bft/proto`, so Rust and Go nodes share one
//! definition. `protox` compiles the files in Rust, so no `protoc` is needed.

use std::path::{Path, PathBuf};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let root = Path::new("../../../bft/proto");
    let includes = [root, Path::new("proto")];
    for dir in includes {
        println!("cargo:rerun-if-changed={}", dir.display());
    }
    let mut files = Vec::new();
    collect(&root.join("tendermint"), &mut files)?;
    files.sort();
    prost_build::Config::new()
        .bytes(["."])
        .extern_path(".tendermint.types.Evidence", "crate::evidence::Evidence")
        .include_file("proto.rs")
        .compile_fds(protox::compile(files, includes)?)?;
    Ok(())
}

fn collect(dir: &Path, files: &mut Vec<PathBuf>) -> std::io::Result<()> {
    for entry in std::fs::read_dir(dir)? {
        let path = entry?.path();
        if path.is_dir() {
            collect(&path, files)?;
        } else if path.extension().is_some_and(|e| e == "proto") {
            files.push(path);
        }
    }
    Ok(())
}
