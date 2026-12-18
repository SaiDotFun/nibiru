//! The call depth limit must stop every recursion shape at the same depth,
//! with the same error and gas, under both compilers and on every CPU. The
//! test hashes those results and compares them with one expected value.

use std::fmt::Write;

use cosmwasm_vm::internals::{
    compile, make_compiling_engine, make_runtime_engine,
};
use cosmwasm_vm::Size;
use sha2::{Digest, Sha256};
use wasmer::{imports, Engine, Instance, Module, Store, Value};

const GAS: &str = "wasmer_metering_remaining_points";
const STACK_USED: &str = "cosmwasm_vm_stack_used";
const AMPLE_GAS: i64 = i64::MAX;

/// The limit, `MAX_CALL_DEPTH` in the crate.
const MAX_CALL_DEPTH: i32 = 1000;

/// Results of all shapes under Singlepass and Cranelift on x86_64 and aarch64.
const EXPECTED: &str =
    "d123ea7e743b0616ca27be66fec25d3e29d496a3c871ac13af699a3367a9de44";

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
        write!(load, "(local.set $l{i} (i64.load (i32.const {})))", 8 * i)
            .unwrap();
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
    let pass: String =
        (1..=params).map(|i| format!("(local.get {i})")).collect();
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

/// The most `i64` locals of [`locals_shape`] whose native frame is certain
/// to fit `MAX_NATIVE_FRAME` (60 KiB) in the crate.
const FRAME_LIMIT_LOCALS: usize = 60 * 1024 / 8;

/// Each shape with the number of functions that run at once in `rec(0)`.
fn shapes() -> Vec<(String, String, i32)> {
    let mut shapes = vec![
        ("small".to_string(), bare_shape("(call $go)"), 2),
        (
            "small-indirect".to_string(),
            bare_shape("(call_indirect (i32.const 0))"),
            2,
        ),
        ("locals-0".to_string(), locals_shape(0), 1),
        ("locals-5000".to_string(), locals_shape(5000), 1),
    ];
    for ty in ["i64", "f64"] {
        shapes.push((format!("wide-call-49-{ty}"), params_shape(49, ty), 2));
        shapes.push((
            format!("operands-2000-{ty}"),
            operands_shape(2000, ty),
            1,
        ));
    }
    shapes
}

#[test]
fn every_shape_stops_at_the_same_depth_with_the_same_error() {
    let mut report = String::new();
    for (name, wat, base) in shapes() {
        let module = load(&wat);
        // The deepest recursion that keeps to the limit.
        let deepest = MAX_CALL_DEPTH - base;
        for depth in [0, deepest, deepest + 1, i32::MAX] {
            let (result, gas_used, stack_used) = call(&module, depth);
            if depth <= deepest {
                assert!(result.is_ok(), "{name} at depth {depth}: {result:?}");
                assert_eq!(stack_used, 0, "{name} at depth {depth}");
            } else {
                // Never the native stack: that error is "call stack exhausted".
                assert_eq!(
                    result,
                    Err("unreachable".into()),
                    "{name} at depth {depth}"
                );
                assert_eq!(stack_used, i64::MAX, "{name} at depth {depth}");
            }
            writeln!(
                report,
                "{name} {depth} {result:?} {gas_used} {stack_used}"
            )
            .unwrap();
        }
    }
    let digest = hex::encode(Sha256::digest(&report));
    assert_eq!(digest, EXPECTED, "results:\n{report}");
}

#[test]
fn function_over_the_frame_limit_does_not_compile() {
    let compile_locals = |locals| {
        let wasm = wat::parse_str(locals_shape(locals)).unwrap();
        compile(&make_compiling_engine(None), &wasm)
    };
    compile_locals(FRAME_LIMIT_LOCALS - 100).unwrap();
    let error = compile_locals(FRAME_LIMIT_LOCALS + 100)
        .unwrap_err()
        .to_string();
    assert!(error.contains("native stack frame"), "{error}");
}
