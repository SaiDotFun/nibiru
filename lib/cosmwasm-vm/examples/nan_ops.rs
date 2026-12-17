//! Runs every float operator the gatekeeper admits on NaN and edge inputs
//! and prints the result bits, one line per case. Diff the output of a
//! default build against a `--features cranelift` build.
//! Usage: cargo run --example nan_ops [--features cranelift]

use std::fmt::Write;

use cosmwasm_vm::internals::make_compiling_engine;
use wasmer::{imports, Instance, Module, Store, Value};

/// Quiet, payload-carrying and signalling NaNs of both signs, then numbers.
const F32: [u64; 13] = [
    0x7fc0_0000, 0xffc0_0000, 0x7fc1_2345, 0xffe1_2345, 0x7f80_0001,
    0xff80_0001, 0x7fa0_0000, 0x3f80_0000, 0xbf80_0000, 0, 0x8000_0000,
    0x7f80_0000, 0xff80_0000,
];
const F64: [u64; 13] = [
    0x7ff8_0000_0000_0000, 0xfff8_0000_0000_0000, 0x7ff8_0000_1234_5678,
    0xfffc_5a5a_0000_0000, 0x7ff0_0000_0000_0001, 0xfff0_0000_0000_0001,
    0x7ff4_0000_0000_0000, 0x3ff0_0000_0000_0000, 0xbff0_0000_0000_0000,
    0, 0x8000_0000_0000_0000, 0x7ff0_0000_0000_0000, 0xfff0_0000_0000_0000,
];

struct Case {
    name: String,
    /// Operand width in bits.
    width: u32,
    arity: usize,
    /// Body with `{a}` and `{b}` where the operands are pushed.
    body: String,
    /// Result type: "f32", "f64", "i32" or "i64".
    result: &'static str,
}

fn cases() -> Vec<Case> {
    let mut cases = Vec::new();
    for width in [32, 64] {
        let f = format!("f{width}");
        let float: &'static str = if width == 32 { "f32" } else { "f64" };
        let int: &'static str = if width == 32 { "i32" } else { "i64" };
        let mut add = |name: String, arity, body: String, result| {
            cases.push(Case { name, width, arity, body, result })
        };
        for op in ["abs", "neg", "ceil", "floor", "trunc", "nearest", "sqrt"] {
            add(format!("{f}.{op}"), 1, format!("{{a}} {f}.{op}"), float);
        }
        for op in ["add", "sub", "mul", "div", "min", "max", "copysign"] {
            add(format!("{f}.{op}"), 2, format!("{{a}} {{b}} {f}.{op}"), float);
        }
        for op in ["eq", "ne", "lt", "gt", "le", "ge"] {
            add(format!("{f}.{op}"), 2, format!("{{a}} {{b}} {f}.{op}"), "i32");
        }
        for (to, sign) in [("i32", "s"), ("i32", "u"), ("i64", "s"), ("i64", "u")] {
            let op = format!("{to}.trunc_{f}_{sign}");
            add(op.clone(), 1, format!("{{a}} {op}"), to);
        }
        let (convert, wide): (_, &'static str) = if width == 32 {
            ("f64.promote_f32", "f64")
        } else {
            ("f32.demote_f64", "f32")
        };
        add(convert.into(), 1, format!("{{a}} {convert}"), wide);
        // The same conversion after arithmetic, which Singlepass marks.
        add(
            format!("{f}.add+{convert}"),
            2,
            format!("{{a}} {{b}} {f}.add {convert}"),
            wide,
        );
        add(format!("{int}.reinterpret_{f}"), 1, format!("{{a}} {int}.reinterpret_{f}"), int);
        add(
            format!("{f}.store+{int}.load"),
            1,
            format!("i32.const 64 {{a}} {f}.store i32.const 64 {int}.load"),
            int,
        );
        add(format!("{f}.pass"), 1, "{a}".into(), float);
        add(format!("{f}.select"), 2, "{a} {b} i32.const 1 select".into(), float);
        for nan in ["nan", "-nan", "nan:0x12345", "-nan:0x200000", "nan:0x1"] {
            add(format!("{f}.const_{nan}"), 0, format!("{f}.const {nan}"), float);
        }
    }
    cases
}

const SOURCES: [&str; 3] = ["param", "reinterpret", "memory"];
const SINKS: [&str; 2] = ["bits", "float"];

fn function(case: &Case, source: &str, sink: &str) -> String {
    let (f, i) = if case.width == 32 { ("f32", "i32") } else { ("f64", "i64") };
    let param = if source == "param" { f } else { i };
    let mut prelude = String::new();
    let mut operands = Vec::new();
    for index in 0..case.arity {
        operands.push(match source {
            "param" => format!("local.get {index}"),
            "reinterpret" => format!("local.get {index} {f}.reinterpret_{i}"),
            _ => {
                let at = 8 * index;
                write!(prelude, "i32.const {at} local.get {index} {i}.store ").unwrap();
                format!("i32.const {at} {f}.load")
            }
        });
    }
    let mut body = case.body.clone();
    for (hole, operand) in ["{a}", "{b}"].iter().zip(&operands) {
        body = body.replace(hole, operand);
    }
    let mut result = case.result;
    if sink == "bits" && result.starts_with('f') {
        let int = if result == "f32" { "i32" } else { "i64" };
        write!(body, " {int}.reinterpret_{result}").unwrap();
        result = int;
    }
    format!(
        "(func (export \"{} {source} {sink}\") (param {}) (result {result}) {prelude}{body})\n",
        case.name,
        vec![param; case.arity].join(" "),
    )
}

fn main() {
    let cases = cases();
    let mut wat = String::from("(module (memory 1)\n");
    for case in &cases {
        for source in SOURCES {
            for sink in SINKS {
                wat += &function(case, source, sink);
            }
        }
    }
    wat += ")";
    let mut store = Store::new(make_compiling_engine(None));
    let module = Module::new(&store, wat::parse_str(&wat).unwrap()).unwrap();
    let instance = Instance::new(&mut store, &module, &imports! {}).unwrap();
    let gas = instance.exports.get_global("wasmer_metering_remaining_points").unwrap();

    for case in &cases {
        let inputs = if case.width == 32 { F32 } else { F64 };
        let mut args: Vec<Vec<u64>> = vec![vec![]];
        for _ in 0..case.arity {
            args = args
                .iter()
                .flat_map(|head| inputs.iter().map(move |x| [&head[..], &[*x]].concat()))
                .collect();
        }
        for source in SOURCES {
            for sink in SINKS {
                let name = format!("{} {source} {sink}", case.name);
                let function = instance.exports.get_function(&name).unwrap();
                for bits in &args {
                    gas.set(&mut store, Value::I64(i64::MAX)).unwrap();
                    let values: Vec<Value> = bits
                        .iter()
                        .map(|&x| match (source, case.width) {
                            ("param", 32) => Value::F32(f32::from_bits(x as u32)),
                            ("param", _) => Value::F64(f64::from_bits(x)),
                            (_, 32) => Value::I32(x as u32 as i32),
                            _ => Value::I64(x as i64),
                        })
                        .collect();
                    let out = match function.call(&mut store, &values) {
                        Ok(results) => match results[0] {
                            Value::I32(x) => format!("{:#010x}", x as u32),
                            Value::I64(x) => format!("{:#018x}", x as u64),
                            Value::F32(x) => format!("{:#010x}", x.to_bits()),
                            Value::F64(x) => format!("{:#018x}", x.to_bits()),
                            _ => unreachable!(),
                        },
                        Err(err) => format!("ERR {}", err.message()),
                    };
                    let shown: Vec<String> = bits.iter().map(|x| format!("{x:#x}")).collect();
                    println!("{name} [{}] => {out}", shown.join(","));
                }
            }
        }
    }
}
