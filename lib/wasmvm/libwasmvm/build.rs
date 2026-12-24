use std::env;

fn main() {
    println!(
        "cargo:rustc-env=WASMVM_TARGET={}",
        env::var("TARGET").unwrap()
    );
    let crate_dir = env::var("CARGO_MANIFEST_DIR").unwrap();

    cbindgen::generate(crate_dir)
        .expect("Unable to generate bindings")
        .write_to_file("bindings.h");
}
