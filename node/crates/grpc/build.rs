//! Compiles the application's `.proto` files into one descriptor file. The JSON
//! form of every message is derived from it.

use std::path::{Path, PathBuf};

use protox::Compiler;

type Result<T> = std::result::Result<T, Box<dyn std::error::Error>>;

fn main() -> Result<()> {
    let repo = Path::new("../../..");
    // `proto/ibc` here is a copy, because old blocks hold IBC transactions and
    // must stay readable after the node drops IBC.
    let ibc = PathBuf::from("proto/ibc");
    let app = [repo.join("lib/cosmos-sdk/proto"), repo.join("proto")];
    let includes = [
        app[0].clone(),
        app[1].clone(),
        repo.join("bft/proto"),
        repo.join("lib/third_party/cosmos/gogoproto"),
        "proto".into(),
    ];

    let mut files = Vec::new();
    for root in app.iter().chain([&ibc]) {
        println!("cargo:rerun-if-changed={}", root.display());
        collect(root, &mut files)?;
    }
    println!("cargo:rerun-if-changed=proto");
    files.sort();
    let mut compiler = Compiler::new(includes)?;
    compiler.include_imports(true).open_files(files)?;
    let out = PathBuf::from(std::env::var("OUT_DIR")?).join("descriptors.bin");
    std::fs::write(out, compiler.encode_file_descriptor_set())?;
    Ok(())
}

fn collect(dir: &Path, files: &mut Vec<PathBuf>) -> std::io::Result<()> {
    for entry in std::fs::read_dir(dir)? {
        let path = entry?.path();
        // `module` holds configuration of the Go dependency injection.
        if path.is_dir() && !path.ends_with("module") {
            collect(&path, files)?;
        } else if path.extension().is_some_and(|e| e == "proto") {
            files.push(path);
        }
    }
    Ok(())
}
