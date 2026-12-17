//! Counts float operators per Wasm file, one JSON line each.
//! Usage: cargo run --example float_ops -- <file.wasm>...

use std::collections::BTreeMap;

use wasmer::wasmparser::{Parser, Payload};

fn main() {
    for path in std::env::args().skip(1) {
        let wasm = std::fs::read(&path).unwrap();
        let mut ops = BTreeMap::<String, u64>::new();
        for payload in Parser::new(0).parse_all(&wasm) {
            if let Payload::CodeSectionEntry(body) = payload.unwrap() {
                for op in body.get_operators_reader().unwrap() {
                    // Debug prints the variant name, then any fields.
                    let debug = format!("{:?}", op.unwrap());
                    let name = debug.split([' ', '{', '(']).next().unwrap();
                    if name.contains("F32") || name.contains("F64") {
                        *ops.entry(name.to_string()).or_default() += 1;
                    }
                }
            }
        }
        let counts: Vec<String> =
            ops.iter().map(|(name, n)| format!("\"{name}\":{n}")).collect();
        println!(
            "{{\"file\":\"{path}\",\"float_ops\":{},\"ops\":{{{}}}}}",
            ops.values().sum::<u64>(),
            counts.join(",")
        );
    }
}
