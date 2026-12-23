//! Generates the ABCI types from the proto files that `bft/` uses, so both
//! sides of the socket always share one definition. `protox` compiles them in
//! Rust, so no `protoc` is needed.

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let includes = ["../../../bft/proto", "proto"];
    for dir in includes {
        println!("cargo:rerun-if-changed={dir}");
    }
    let files = protox::compile(["tendermint/abci/types.proto"], includes)?;
    prost_build::Config::new()
        .bytes(["."])
        .include_file("proto.rs")
        .compile_fds(files)?;
    Ok(())
}
