//! Runs every float operator the gatekeeper admits on NaN and edge inputs
//! and checks the result bits against one expected hash, so Singlepass and
//! Cranelift (`--features cranelift`) must agree. Set `NAN_RESULTS_DUMP` to
//! a file path to write one line per case for a diff.

use std::fmt::Write;

use cosmwasm_vm::internals::make_compiling_engine;
use sha2::{Digest, Sha256};
use wasmer::{imports, Instance, Module, Store, Value};

/// Quiet, payload-carrying and signalling NaNs of both signs, then numbers.
const F32: [u64; 13] = [
    0x7fc0_0000,
    0xffc0_0000,
    0x7fc1_2345,
    0xffe1_2345,
    0x7f80_0001,
    0xff80_0001,
    0x7fa0_0000,
    0x3f80_0000,
    0xbf80_0000,
    0,
    0x8000_0000,
    0x7f80_0000,
    0xff80_0000,
];
const F64: [u64; 13] = [
    0x7ff8_0000_0000_0000,
    0xfff8_0000_0000_0000,
    0x7ff8_0000_1234_5678,
    0xfffc_5a5a_0000_0000,
    0x7ff0_0000_0000_0001,
    0xfff0_0000_0000_0001,
    0x7ff4_0000_0000_0000,
    0x3ff0_0000_0000_0000,
    0xbff0_0000_0000_0000,
    0,
    0x8000_0000_0000_0000,
    0x7ff0_0000_0000_0000,
    0xfff0_0000_0000_0000,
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
            cases.push(Case {
                name,
                width,
                arity,
                body,
                result,
            })
        };
        for op in ["abs", "neg", "ceil", "floor", "trunc", "nearest", "sqrt"] {
            add(format!("{f}.{op}"), 1, format!("{{a}} {f}.{op}"), float);
        }
        for op in ["add", "sub", "mul", "div", "min", "max", "copysign"] {
            add(
                format!("{f}.{op}"),
                2,
                format!("{{a}} {{b}} {f}.{op}"),
                float,
            );
        }
        for op in ["eq", "ne", "lt", "gt", "le", "ge"] {
            add(
                format!("{f}.{op}"),
                2,
                format!("{{a}} {{b}} {f}.{op}"),
                "i32",
            );
        }
        for (to, sign) in
            [("i32", "s"), ("i32", "u"), ("i64", "s"), ("i64", "u")]
        {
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
        add(
            format!("{int}.reinterpret_{f}"),
            1,
            format!("{{a}} {int}.reinterpret_{f}"),
            int,
        );
        add(
            format!("{f}.store+{int}.load"),
            1,
            format!("i32.const 64 {{a}} {f}.store i32.const 64 {int}.load"),
            int,
        );
        add(format!("{f}.pass"), 1, "{a}".into(), float);
        add(
            format!("{f}.select"),
            2,
            "{a} {b} i32.const 1 select".into(),
            float,
        );
        // Where the unmarked NaN travels before the conversion.
        let narrow = if width == 32 {
            "f32.demote_f64"
        } else {
            "f64.promote_f32"
        };
        for (via, body) in [
            ("call_in", format!("{{a}} call $id_{f} {convert}")),
            (
                "global_in",
                format!("{{a}} global.set $g_{f} global.get $g_{f} {convert}"),
            ),
            (
                "block_in",
                format!("block (result {f}) {{a}} end {convert}"),
            ),
        ] {
            add(format!("{convert}.{via}"), 1, body, wide);
        }
        // A result Singlepass has marked but not yet canonicalized, from a
        // conversion or from arithmetic, followed by each operator that
        // takes it. `p` leaves that result, of type `t`, on the stack.
        let add_same = format!("{{a}} {{a}} {f}.add");
        for (producer, p, t) in [
            (convert, format!("{{a}} {convert}"), wide),
            ("add", add_same, float),
        ] {
            let i: &'static str = if t == "f32" { "i32" } else { "i64" };
            let l = if t == "f32" { "{l32}" } else { "{l64}" };
            let table = if t == "f32" { 0 } else { 1 };
            // Loaded values occupy float registers (at most 32 per target),
            // so the result spills.
            let fill = format!("i32.const 128 {t}.load ").repeat(40);
            // The conversion out of `t`, and its result type.
            let (back, o) = if t == "f32" {
                ("f64.promote_f32", "f64")
            } else {
                ("f32.demote_f64", "f32")
            };
            let drops = "drop ".repeat(40);
            for (then, body, result) in [
                ("neg", format!("{p} {t}.neg"), t),
                ("abs", format!("{p} {t}.abs"), t),
                ("copysign_a", format!("{p} {t}.const -1 {t}.copysign"), t),
                ("copysign_b", format!("{t}.const 1 {p} {t}.copysign"), t),
                ("store", format!("i32.const 64 {p} {t}.store i32.const 64 {i}.load"), i),
                (
                    "spilled_store",
                    format!("{fill}i32.const 64 {p} {t}.store {drops}i32.const 64 {i}.load"),
                    i,
                ),
                (
                    "spilled_neg",
                    format!("{fill}{p} {t}.neg local.set {l} {drops}local.get {l}"),
                    t,
                ),
                ("select_a", format!("{p} {t}.const 1 i32.const 1 select"), t),
                ("select_b", format!("{t}.const 1 {p} i32.const 0 select"), t),
                ("if_then", format!("i32.const 1 if (result {t}) {p} else {t}.const 1 end"), t),
                ("if_else", format!("i32.const 0 if (result {t}) {t}.const 1 else {p} end"), t),
                ("block", format!("block (result {t}) {p} end"), t),
                ("loop", format!("loop (result {t}) {p} end"), t),
                ("br", format!("block (result {t}) {p} br 0 end"), t),
                ("br_if", format!("block (result {t}) {p} i32.const 1 br_if 0 end"), t),
                ("br_table", format!("block (result {t}) {p} i32.const 0 br_table 0 0 end"), t),
                ("local_set", format!("{p} local.set {l} local.get {l}"), t),
                ("local_tee", format!("{p} local.tee {l}"), t),
                ("local_tee_reload", format!("{p} local.tee {l} drop local.get {l}"), t),
                (
                    "loop_param",
                    format!("{p} loop (param {t}) (result {o}) {back} end"),
                    o,
                ),
                (
                    "loop_backedge",
                    format!(
                        "{p} loop (param {t}) (result {o}) local.get {{li}} \
                         if (param {t}) (result {o}) {back} \
                         else i32.const 1 local.set {{li}} br 1 end end"
                    ),
                    o,
                ),
                ("global", format!("{p} global.set $g_{t} global.get $g_{t}"), t),
                ("call", format!("{p} call $id_{t}"), t),
                (
                    "call_indirect",
                    format!("{p} i32.const {table} call_indirect (type $t_{t})"),
                    t,
                ),
            ] {
                add(format!("{f}.{producer}.{then}"), 1, body, result);
            }
        }
        add(
            format!("{convert}+{narrow}"),
            1,
            format!("{{a}} {convert} {narrow}"),
            float,
        );
        add(
            format!("{convert}+{narrow}+{convert}"),
            1,
            format!("{{a}} {convert} {narrow} {convert}"),
            wide,
        );
        for nan in ["nan", "-nan", "nan:0x12345", "-nan:0x200000", "nan:0x1"] {
            add(
                format!("{f}.const_{nan}"),
                0,
                format!("{f}.const {nan}"),
                float,
            );
        }
    }
    cases
}

const SOURCES: [&str; 3] = ["param", "reinterpret", "memory"];
const SINKS: [&str; 2] = ["bits", "float"];

fn function(case: &Case, source: &str, sink: &str) -> String {
    let (f, i) = if case.width == 32 {
        ("f32", "i32")
    } else {
        ("f64", "i64")
    };
    let param = if source == "param" { f } else { i };
    let mut prelude = String::new();
    let mut operands = Vec::new();
    for index in 0..case.arity {
        operands.push(match source {
            "param" => format!("local.get {index}"),
            "reinterpret" => format!("local.get {index} {f}.reinterpret_{i}"),
            _ => {
                let at = 8 * index;
                write!(prelude, "i32.const {at} local.get {index} {i}.store ")
                    .unwrap();
                format!("i32.const {at} {f}.load")
            }
        });
    }
    let mut body = case.body.clone();
    for (hole, operand) in ["{a}", "{b}"].iter().zip(&operands) {
        body = body.replace(hole, operand);
    }
    // Every function declares f32, f64 and i32 locals after its parameters.
    body = body.replace("{l32}", &case.arity.to_string());
    body = body.replace("{l64}", &(case.arity + 1).to_string());
    body = body.replace("{li}", &(case.arity + 2).to_string());
    let mut result = case.result;
    if sink == "bits" && result.starts_with('f') {
        let int = if result == "f32" { "i32" } else { "i64" };
        write!(body, " {int}.reinterpret_{result}").unwrap();
        result = int;
    }
    format!(
        "(func (export \"{} {source} {sink}\") (param {}) (result {result}) (local f32 f64 i32) {prelude}{body})\n",
        case.name,
        vec![param; case.arity].join(" "),
    )
}

#[test]
fn nan_results_match_on_both_compilers() {
    let cases = cases();
    let mut wat = String::from(
        "(module (memory 1)
        (global $g_f32 (mut f32) (f32.const 0))
        (global $g_f64 (mut f64) (f64.const 0))
        (func $id_f32 (param f32) (result f32) local.get 0)
        (func $id_f64 (param f64) (result f64) local.get 0)
        (type $t_f32 (func (param f32) (result f32)))
        (type $t_f64 (func (param f64) (result f64)))
        (table 2 funcref)
        (elem (i32.const 0) $id_f32 $id_f64)\n",
    );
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
    let gas = instance
        .exports
        .get_global("wasmer_metering_remaining_points")
        .unwrap();

    let mut lines = String::new();
    for case in &cases {
        let inputs = if case.width == 32 { F32 } else { F64 };
        let mut args: Vec<Vec<u64>> = vec![vec![]];
        for _ in 0..case.arity {
            args = args
                .iter()
                .flat_map(|head| {
                    inputs.iter().map(move |x| [&head[..], &[*x]].concat())
                })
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
                            ("param", 32) => {
                                Value::F32(f32::from_bits(x as u32))
                            }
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
                    let shown: Vec<String> =
                        bits.iter().map(|x| format!("{x:#x}")).collect();
                    writeln!(lines, "{name} [{}] => {out}", shown.join(","))
                        .unwrap();
                }
            }
        }
    }
    if let Ok(path) = std::env::var("NAN_RESULTS_DUMP") {
        std::fs::write(path, &lines).unwrap();
    }
    assert_eq!(lines.lines().count(), 41088);
    assert_eq!(
        hex::encode(Sha256::digest(&lines)),
        "7adbdcffabed6f0c9f7ab0da5f8a0bea47024533a6701248c95fa8c464316504"
    );
}
