//! The call stack limit must stop every recursion shape at the same depth,
//! with the same error and gas, under both compilers and on every CPU. The
//! test hashes those results and compares them with one expected value.

use std::fmt::Write;

use cosmwasm_vm::internals::{compile, make_compiling_engine, make_runtime_engine};
use cosmwasm_vm::Size;
use sha2::{Digest, Sha256};
use wasmer::{imports, Engine, Instance, Module, Store, Value};

const GAS: &str = "wasmer_metering_remaining_points";
const STACK_USED: &str = "cosmwasm_vm_stack_used";
const AMPLE_GAS: i64 = i64::MAX;

/// Results of all shapes under Singlepass and Cranelift on x86_64 and aarch64.
const EXPECTED: &str =
    "febb93083cacba07657cf3b79045165167cf0047771464136449a7cf6ec4394e";

/// A module compiled and loaded the way the cache does it.
fn load(wat: &str) -> (Engine, Module) {
    let wasm = wat::parse_str(wat).unwrap();
    let compiled = compile(&make_compiling_engine(None), &wasm).unwrap();
    let engine = make_runtime_engine(Some(Size::mebi(32)));
    let module =
        unsafe { Module::deserialize(&engine, compiled.serialize().unwrap()) };
    (engine, module.unwrap())
}

/// Calls export `rec` in a new instance. Returns the result or error text,
/// the gas used, and the stack counter afterwards.
fn call(
    (engine, module): &(Engine, Module),
    depth: i32,
) -> (Result<String, String>, i64, i64) {
    let mut store = Store::new(engine.clone());
    let instance = Instance::new(&mut store, module, &imports! {}).unwrap();
    let global = |name| instance.exports.get_global(name).unwrap();
    global(GAS).set(&mut store, Value::I64(AMPLE_GAS)).unwrap();
    let result = instance
        .exports
        .get_function("rec")
        .unwrap()
        .call(&mut store, &[Value::I32(depth)])
        .map(|values| format!("{values:?}"))
        .map_err(|error| error.message());
    let gas_left = global(GAS).get(&mut store).unwrap_i64();
    let stack_used = global(STACK_USED).get(&mut store).unwrap_i64();
    (result, AMPLE_GAS - gas_left, stack_used)
}

/// Recursion with `locals` locals that are loaded from memory and read
/// after the call, so no compiler can drop them.
fn locals_shape(locals: usize) -> String {
    let mut declare = String::new();
    let mut load = String::new();
    let mut sum = String::from("(local.get $r)");
    for i in 0..locals {
        write!(declare, "(local $l{i} i64)").unwrap();
        write!(load, "(local.set $l{i} (i64.load (i32.const {})))", 8 * i).unwrap();
        sum = format!("(i64.add {sum} (local.get $l{i}))");
    }
    format!(
        r#"(module (memory 1)
          (func $rec (export "rec") (param $n i32) (result i64) (local $r i64) {declare}
            (if (i32.eqz (local.get $n)) (then (return (i64.const 1))))
            {load}
            (local.set $r (call $rec (i32.sub (local.get $n) (i32.const 1))))
            {sum}))"#
    )
}

/// Recursion with `operands` values of type `ty` on the operand stack
/// across the call.
fn operands_shape(operands: usize, ty: &str) -> String {
    let mut push = String::new();
    for i in 0..operands {
        write!(push, "({ty}.load (i32.const {}))", 8 * i).unwrap();
    }
    let add = format!("{ty}.add ").repeat(operands);
    format!(
        r#"(module (memory 1)
          (func $rec (export "rec") (param $n i32) (result {ty})
            (if (i32.eqz (local.get $n)) (then (return ({ty}.const 1))))
            {push}
            (call $rec (i32.sub (local.get $n) (i32.const 1)))
            {add}))"#
    )
}

/// Recursion that passes `params` arguments of type `ty` besides the depth.
fn params_shape(params: usize, ty: &str) -> String {
    let declare = format!("(param {ty})").repeat(params);
    let pass: String = (1..=params).map(|i| format!("(local.get {i})")).collect();
    let sum = (1..=params).fold(String::from("(local.get $r)"), |sum, i| {
        format!("({ty}.add {sum} (local.get {i}))")
    });
    let first = format!("({ty}.load (i32.const 0))").repeat(params);
    format!(
        r#"(module (memory 1)
          (func $go (param $n i32) {declare} (result {ty}) (local $r {ty})
            (if (i32.eqz (local.get $n)) (then (return ({ty}.const 1))))
            (local.set $r (call $go (i32.sub (local.get $n) (i32.const 1)) {pass}))
            {sum})
          (func (export "rec") (param $n i32) (result {ty})
            (call $go (local.get $n) {first})))"#
    )
}

/// Recursion through a function with no parameters, locals, or operands.
/// `call` is the instruction that recurses.
fn bare_shape(call: &str) -> String {
    format!(
        r#"(module (global $n (mut i32) (i32.const 0))
          (table 1 funcref) (elem (i32.const 0) $go)
          (func $go
            (global.set $n (i32.sub (global.get $n) (i32.const 1)))
            (if (global.get $n) (then {call})))
          (func (export "rec") (param i32) (result i64)
            (global.set $n (i32.add (local.get 0) (i32.const 1)))
            (call $go)
            (i64.const 1)))"#
    )
}

/// Two functions with different frames that call each other.
const MUTUAL: &str = r#"(module (memory 1)
  (func $even (param $n i32) (result i64) (local $a i64) (local $b i64)
    (if (i32.eqz (local.get $n)) (then (return (i64.const 1))))
    (local.set $a (i64.load (i32.const 0)))
    (local.set $b (i64.load (i32.const 8)))
    (i64.add (i64.add (local.get $a) (local.get $b))
      (call $odd (i32.sub (local.get $n) (i32.const 1)))))
  (func $odd (param $n i32) (result i64)
    (if (i32.eqz (local.get $n)) (then (return (i64.const 2))))
    (i64.load (i32.const 16)) (i64.load (i32.const 24)) (i64.load (i32.const 32))
    (call $even (i32.sub (local.get $n) (i32.const 1)))
    i64.add i64.add i64.add)
  (func (export "rec") (param $n i32) (result i64) (call $even (local.get $n))))"#;

/// Recursion through a small frame in a function that, on another path,
/// calls helpers with the given parameter lists. `locals` values of type
/// `ty` stay live across the recursive call. `call` makes the first
/// helper call.
fn wide_shape(helpers: &[String], locals: usize, ty: &str, call: &str) -> String {
    let mut functions = String::new();
    let mut calls = String::new();
    for (i, params) in helpers.iter().enumerate() {
        let declare: String =
            params.split(' ').map(|ty| format!("(param {ty})")).collect();
        let arguments: String = params
            .split(' ')
            .map(|ty| format!("({ty}.load (i32.const 0))"))
            .collect();
        write!(functions, "(type $t{i} (func {declare})) (func $h{i} (type $t{i}))")
            .unwrap();
        if i == 0 {
            write!(calls, "{arguments} {call}").unwrap();
        } else {
            write!(calls, "(call $h{i} {arguments})").unwrap();
        }
    }
    let mut declare = String::new();
    let mut load = String::new();
    let mut sum = format!("({ty}.const 1)");
    for i in 0..locals {
        write!(declare, "(local $l{i} {ty})").unwrap();
        write!(load, "(local.set $l{i} ({ty}.load (i32.const {})))", 8 * i).unwrap();
        sum = format!("({ty}.add {sum} (local.get $l{i}))");
    }
    format!(
        r#"(module (memory 1) (table 1 funcref) (elem (i32.const 0) $h0)
          {functions}
          (func $go (param $n i32) (result {ty}) {declare}
            (if (i32.eqz (local.get $n)) (then {calls} (return ({ty}.const 1))))
            {load}
            (drop (call $go (i32.sub (local.get $n) (i32.const 1))))
            {sum})
          (func (export "rec") (param $n i32) (result i64)
            (drop (call $go (local.get $n)))
            (i64.const 1)))"#
    )
}

/// Recursion through a small frame in a function whose other path keeps
/// many values alive: `peak` operands of type `ty` at once, then `rounds`
/// times `across` values held across a call. The path returns their sum,
/// so no compiler can drop them.
fn pressure_shape(peak: usize, rounds: usize, across: usize, ty: &str) -> String {
    let load = |count: usize| -> String {
        (0..count).map(|i| format!("({ty}.load (i32.const {}))", 8 * i)).collect()
    };
    let add = |count: usize| format!("{ty}.add ").repeat(count);
    let round = format!(
        "(local.get $sum) {} (call $h) {} (local.set $sum)",
        load(across),
        add(across + 1)
    );
    format!(
        r#"(module (memory 1)
          (func $h (result {ty}) ({ty}.load (i32.const 0)))
          (func $go (param $n i32) (result {ty}) (local $sum {ty})
            (if (i32.eqz (local.get $n))
              (then
                {peak} {sum} (local.set $sum)
                {rounds}
                (return (local.get $sum))))
            (call $go (i32.sub (local.get $n) (i32.const 1))))
          (func (export "rec") (param $n i32) (result i64)
            (drop (call $go (local.get $n)))
            (i64.const 1)))"#,
        peak = load(peak),
        sum = add(peak - 1),
        rounds = round.repeat(rounds),
    )
}

/// Recursion through a small frame in a function whose other path sets
/// `locals` locals inside `depth` nested blocks, each of which can be left
/// before the locals are set, so their values merge at every block end.
fn merge_shape(locals: usize, depth: usize, ty: &str) -> String {
    let each = |text: &dyn Fn(usize) -> String, count: usize| -> String {
        (0..count).map(text).collect()
    };
    let leave = each(
        &|i| format!("(br_if {i} (i32.load (i32.const {})))", 8 * i),
        depth,
    );
    let set = each(
        &|i| format!("(local.set {} ({ty}.load (i32.const {})))", i + 1, 8 * i),
        locals,
    );
    let sum = each(&|i| format!("(local.get {}) {ty}.add ", i + 1), locals);
    format!(
        r#"(module (memory 1)
          (func $h (result {ty}) ({ty}.load (i32.const 0)))
          (func $go (param $n i32) (result {ty}) (local {declared})
            (if (i32.eqz (local.get $n))
              (then
                {open} {leave} {set} {close}
                (return (call $h) {sum})))
            (call $go (i32.sub (local.get $n) (i32.const 1))))
          (func (export "rec") (param $n i32) (result i64)
            (drop (call $go (local.get $n)))
            (i64.const 1)))"#,
        declared = format!("{ty} ").repeat(locals),
        open = "(block ".repeat(depth),
        close = ")".repeat(depth),
    )
}

/// Like [`pressure_shape`], with every value read by one operator from its
/// own global and `count` of them alive at once.
fn globals_shape(count: usize, ty: &str) -> String {
    let each = |text: &dyn Fn(usize) -> String| -> String {
        (0..count).map(text).collect()
    };
    format!(
        r#"(module
          {globals}
          (func $sink (param {params}))
          (func $go (param $n i32)
            (if (i32.eqz (local.get $n))
              (then {gets} {sinks} (return)))
            (call $go (i32.sub (local.get $n) (i32.const 1))))
          (func (export "rec") (param $n i32) (result i64)
            (call $go (local.get $n))
            (i64.const 1)))"#,
        globals = each(&|i| format!("(global $g{i} (mut {ty}) ({ty}.const {i}))")),
        params = list(50, ty),
        gets = each(&|i| format!("(global.get $g{i})")),
        sinks = "(call $sink)".repeat(count / 50),
    )
}

/// `count` parameters of type `ty`.
fn list(count: usize, ty: &str) -> String {
    vec![ty; count].join(" ")
}

/// A function whose frame alone is larger than the whole budget.
fn oversized_shape() -> String {
    format!(
        r#"(module (func (export "rec") (param i32) (result i64)
          {} (i64.const 1)))"#,
        "nop ".repeat(2_100_000)
    )
}

fn shapes() -> Vec<(String, String)> {
    let mut shapes = Vec::new();
    for locals in [0, 1, 4, 16, 64, 256, 5000] {
        shapes.push((format!("locals-{locals}"), locals_shape(locals)));
    }
    for ty in ["i64", "i32", "f64", "f32"] {
        for operands in [1, 8, 64, 2000] {
            shapes.push((format!("operands-{operands}-{ty}"), operands_shape(operands, ty)));
        }
        for params in [1, 4, 5, 8, 9, 16, 49] {
            shapes.push((format!("params-{params}-{ty}"), params_shape(params, ty)));
        }
    }
    shapes.push(("bare".into(), bare_shape("(call $go)")));
    shapes.push((
        "bare-indirect".into(),
        bare_shape("(call_indirect (i32.const 0))"),
    ));
    shapes.push(("mutual".into(), MUTUAL.into()));
    for ty in ["i64", "f64"] {
        for (call, name) in
            [("(call $h0)", "wide"), ("(i32.const 0) (call_indirect (type $t0))", "wide-indirect")]
        {
            shapes.push((
                format!("{name}-50-{ty}"),
                wide_shape(&[list(50, ty)], 0, "i64", call),
            ));
        }
        shapes.push((
            format!("wide-50-{ty}-live-16-{ty}"),
            wide_shape(&[list(50, ty)], 16, ty, "(call $h0)"),
        ));
    }
    shapes.push((
        "wide-25-i64-25-f64".into(),
        wide_shape(&[list(25, "i64") + " " + &list(25, "f64")], 0, "i64", "(call $h0)"),
    ));
    shapes.push((
        "wide-many-sites".into(),
        wide_shape(
            &[10, 50, 20, 50, 30, 40, 6, 50].map(|n| list(n, "i64")),
            4,
            "f64",
            "(call $h0)",
        ),
    ));
    for ty in ["i64", "f64"] {
        shapes.push((format!("pressure-peak-2000-{ty}"), pressure_shape(2000, 0, 0, ty)));
        shapes.push((format!("pressure-peak-64-{ty}"), pressure_shape(64, 0, 0, ty)));
        shapes.push((format!("merge-64x64-{ty}"), merge_shape(64, 64, ty)));
        shapes.push((
            format!("pressure-rounds-2000x8-{ty}"),
            pressure_shape(1, 2000, 8, ty),
        ));
    }
    for ty in ["i64", "f64"] {
        shapes.push((format!("pressure-globals-2000-{ty}"), globals_shape(2000, ty)));
    }
    shapes.push(("oversized".into(), oversized_shape()));
    shapes
}

#[test]
fn every_shape_stops_at_the_same_depth_with_the_same_error() {
    let mut report = String::new();
    for (name, wat) in shapes() {
        let module = load(&wat);
        // Deepest recursion that returns.
        let (mut ok, mut fail) = (-1, 1 << 21);
        while fail - ok > 1 {
            let middle = ok + (fail - ok) / 2;
            match call(&module, middle).0 {
                Ok(_) => ok = middle,
                Err(_) => fail = middle,
            }
        }
        for depth in [0, ok, ok + 1, i32::MAX] {
            let (result, gas_used, stack_used) = call(&module, depth);
            if let Err(error) = &result {
                // Never the native stack: that error is "call stack exhausted".
                assert_eq!(error, "unreachable", "{name} at depth {depth}");
                assert_eq!(stack_used, i64::MAX, "{name} at depth {depth}");
            } else {
                assert_eq!(stack_used, 0, "{name} at depth {depth}");
            }
            writeln!(report, "{name} {depth} {result:?} {gas_used} {stack_used}").unwrap();
        }
    }
    let digest = hex::encode(Sha256::digest(&report));
    assert_eq!(digest, EXPECTED, "results:\n{report}");
}
