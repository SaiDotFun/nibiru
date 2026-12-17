//! Differential runner for the Wasm compiler backends.
//!
//! Build it twice, with and without feature `cranelift`, run the same suite
//! with each build and on each CPU type, and compare the JSONL they print
//! with `contrib/wasmbench/cl_diff.py`.
//!
//! ```sh
//! cargo run --release --example cldiff -- edge
//! cargo run --release --example cldiff --features cranelift -- fuzz 0 1000
//! ```

use std::collections::BTreeMap;
use std::fmt::Write as _;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};

use arbitrary::Unstructured;
use rand::{rngs::StdRng, Rng, RngCore, SeedableRng};
use serde_json::{json, Value as Json};
use sha2::{Digest, Sha256};
use wasmer::{
    imports, Extern, Instance, InstantiationError, Module, Store, Type, Value,
};

use cosmwasm_std::{coins, Binary, ContractResult, Order};
use cosmwasm_vm::internals::{
    compile, make_compiling_engine, make_runtime_engine,
};
use cosmwasm_vm::testing::{
    mock_backend, mock_env, mock_info, MockApi, MockQuerier, MockStorage,
};
use cosmwasm_vm::{
    call_execute_raw, call_instantiate_raw, call_query_raw,
    capabilities_from_csv, to_vec, Cache, CacheOptions, InstanceOptions, Size,
    Storage,
};

const COMPILER: &str = if cfg!(feature = "cranelift") {
    "cranelift"
} else {
    "singlepass"
};
/// Constant `contractMemoryLimit` in `x/wasm/keeper/keeper.go`.
const MEMORY_LIMIT: Size = Size::mebi(32);
/// Gas no test reaches, so only the stack, memory, or a trap ends the call.
const AMPLE_GAS: u64 = 1 << 62;
const OP_GAS: u64 = 115_000;
const REMAINING: &str = "wasmer_metering_remaining_points";
const EXHAUSTED: &str = "wasmer_metering_points_exhausted";

fn sha(bytes: &[u8]) -> String {
    hex::encode(Sha256::digest(bytes))
}

fn emit(suite: &str, case: &str, mut body: Json) {
    let record = body.as_object_mut().unwrap();
    record.insert("suite".into(), suite.into());
    record.insert("case".into(), case.into());
    record.insert("compiler".into(), COMPILER.into());
    record.insert("arch".into(), std::env::consts::ARCH.into());
    println!("{body}");
}

/// Prints one record that stands for many calls. `CLDIFF_DETAIL=1` prints
/// every call too, to find the call behind a digest mismatch.
fn emit_digest(suite: &str, case: &str, calls: &[Json]) {
    emit_digest_with(suite, case, calls, json!({}));
}

fn emit_digest_with(suite: &str, case: &str, calls: &[Json], mut extra: Json) {
    let mut outcomes = BTreeMap::<String, u64>::new();
    let mut hasher = Sha256::new();
    for (index, call) in calls.iter().enumerate() {
        *outcomes
            .entry(call["outcome"].as_str().unwrap().into())
            .or_default() += 1;
        let mut compared = call.clone();
        let fields = compared.as_object_mut().unwrap();
        fields.remove("error_text");
        fields.remove("fp_control_leak");
        hasher.update(compared.to_string());
        hasher.update(b"\n");
        if std::env::var_os("CLDIFF_DETAIL").is_some() {
            emit(suite, &format!("{case}#{index}"), call.clone());
        }
    }
    extra["calls"] = calls.len().into();
    extra["outcomes"] = json!(outcomes);
    extra["digest"] = hex::encode(hasher.finalize()).into();
    emit(suite, case, extra);
}

/// This thread's floating-point control register: FPCR on aarch64, MXCSR
/// without its status flags on x86_64. Compiled Wasm must leave it alone.
fn fp_control() -> u64 {
    #[cfg(target_arch = "aarch64")]
    unsafe {
        let value: u64;
        std::arch::asm!("mrs {}, fpcr", out(reg) value);
        value
    }
    #[cfg(target_arch = "x86_64")]
    unsafe {
        let mut value = 0u32;
        std::arch::asm!("stmxcsr [{}]", in(reg) &mut value);
        (value & !0x3f) as u64
    }
}

/// Leaks seen so far in this process.
static FP_LEAKS: AtomicU64 = AtomicU64::new(0);
static KEEP_FP_LEAK: AtomicBool = AtomicBool::new(false);

/// Runs compiled Wasm and reports whether it changed the control register.
/// A change is undone, so later calls are judged on their own, unless
/// `KEEP_FP_LEAK` is set.
fn watch_fp<T>(run: impl FnOnce() -> T) -> (T, Option<String>) {
    let before = fp_control();
    let result = run();
    let after = fp_control();
    if after == before {
        return (result, None);
    }
    FP_LEAKS.fetch_add(1, Ordering::Relaxed);
    if !KEEP_FP_LEAK.load(Ordering::Relaxed) {
        set_fp_control(before);
    }
    (result, Some(format!("{before:#x} -> {after:#x}")))
}

fn set_fp_control(value: u64) {
    #[cfg(target_arch = "aarch64")]
    unsafe {
        std::arch::asm!("msr fpcr, {}", in(reg) value);
    }
    #[cfg(target_arch = "x86_64")]
    unsafe {
        let value = value as u32;
        std::arch::asm!("ldmxcsr [{}]", in(reg) &value);
    }
}

struct Vm {
    store: Store,
    instance: Instance,
}

/// Compiles the way `Cache::store_code` does and returns the serialized
/// module, which is what the node's file system cache holds.
fn build(wasm: &[u8]) -> Result<Vec<u8>, Json> {
    let module = compile(&make_compiling_engine(None), wasm).map_err(
        |e| json!({"outcome": "compile_error", "error": e.to_string()}),
    )?;
    Ok(module.serialize().unwrap().to_vec())
}

/// Loads a serialized module the way `Cache::get_module` does.
fn start(serialized: &[u8]) -> Result<Vm, Json> {
    let engine = make_runtime_engine(Some(MEMORY_LIMIT));
    let module = unsafe { Module::deserialize(&engine, serialized) }.unwrap();
    let mut store = Store::new(engine);
    // A start function is compiled code too.
    let (instance, fp_leak) =
        watch_fp(|| Instance::new(&mut store, &module, &imports! {}));
    match instance {
        Ok(instance) => Ok(Vm { store, instance }),
        // `error_text` is what `Instance::from_module` puts in its `VmError`.
        // It can hold a code offset, so comparisons use `error`.
        Err(e) => {
            let mut record = json!({
                "outcome": "instantiate_error",
                "error_text": e.to_string(),
                "error": match e {
                    InstantiationError::Start(trap) => trap.message(),
                    other => other.to_string(),
                },
            });
            if let Some(leak) = fp_leak {
                record["fp_control_leak"] = leak.into();
            }
            Err(record)
        }
    }
}

fn wat(text: &str) -> Vec<u8> {
    wat::parse_str(text).unwrap_or_else(|e| panic!("{e}\n{text}"))
}

fn show(value: &Value) -> String {
    match value {
        Value::I32(v) => format!("i32:{v}"),
        Value::I64(v) => format!("i64:{v}"),
        Value::F32(v) => format!("f32:{:#010x}", v.to_bits()),
        Value::F64(v) => format!("f64:{:#018x}", v.to_bits()),
        other => format!("{other:?}"),
    }
}

impl Vm {
    fn global(&mut self, name: &str) -> Value {
        self.instance
            .exports
            .get_global(name)
            .unwrap()
            .get(&mut self.store)
    }

    /// Hash of every exported memory and global, except the gas globals.
    fn state(&mut self) -> String {
        let mut hasher = Sha256::new();
        for (name, export) in self.instance.exports.iter() {
            match export {
                Extern::Memory(memory) => {
                    hasher.update(memory.view(&self.store).copy_to_vec().unwrap())
                }
                Extern::Global(global)
                    if name != REMAINING && name != EXHAUSTED =>
                {
                    hasher.update(show(&global.get(&mut self.store)))
                }
                _ => {}
            }
        }
        hex::encode(hasher.finalize())
    }

    fn call(&mut self, name: &str, args: &[Value], gas: u64, state: bool) -> Json {
        let exports = &self.instance.exports;
        let remaining = exports.get_global(REMAINING).unwrap().clone();
        let exhausted = exports.get_global(EXHAUSTED).unwrap().clone();
        let function = exports.get_function(name).unwrap().clone();
        remaining
            .set(&mut self.store, Value::I64(gas as i64))
            .unwrap();
        exhausted.set(&mut self.store, Value::I32(0)).unwrap();

        let (result, fp_leak) =
            watch_fp(|| function.call(&mut self.store, args));

        let out_of_gas = self.global(EXHAUSTED).unwrap_i32() != 0;
        let gas_left = self.global(REMAINING).unwrap_i64() as u64;
        let mut record = json!({
            "fn": name,
            "args": args.iter().map(show).collect::<Vec<_>>(),
            "gas_limit": gas,
            "gas_left": gas_left,
            "gas_used": gas.wrapping_sub(gas_left),
        });
        match result {
            Ok(values) => {
                record["outcome"] = "ok".into();
                record["result"] =
                    values.iter().map(show).collect::<Vec<_>>().into();
            }
            Err(error) => {
                record["outcome"] =
                    if out_of_gas { "out_of_gas" } else { "trap" }.into();
                record["error"] = error.message().into();
                record["trap"] = error
                    .to_trap()
                    .map_or("none".into(), |code| code.to_string())
                    .into();
            }
        }
        if state {
            record["state"] = self.state().into();
        }
        if let Some(leak) = fp_leak {
            record["fp_control_leak"] = leak.into();
        }
        record
    }
}

/// Runs each call on a new instance of one module.
fn fresh_calls(
    serialized: &[u8],
    calls: &[(&str, Vec<Value>, u64)],
) -> Vec<Json> {
    calls
        .iter()
        .map(|(name, args, gas)| match start(serialized) {
            Ok(mut vm) => vm.call(name, args, *gas, true),
            Err(error) => error,
        })
        .collect()
}

// ---------------------------------------------------------------- edge

/// `rec(n)` recurses `n` deep and keeps `locals` i64 values alive across
/// the call, so the native frame grows with `locals`.
fn recursion_wat(locals: usize, indirect: bool, loaded: bool) -> String {
    let mut decls = String::new();
    let mut sets = String::new();
    let mut adds = String::new();
    for i in 0..locals {
        write!(decls, "(local $a{i} i64) ").unwrap();
        if loaded {
            // A loaded value cannot be recomputed after the call, so every
            // compiler must keep it in the frame.
            write!(sets, "(local.set $a{i} (i64.load (i32.const {}))) ", i * 8)
                .unwrap();
        } else {
            write!(
                sets,
                "(local.set $a{i} (i64.add (i64.extend_i32_u (local.get $n)) (i64.const {i}))) "
            )
            .unwrap();
        }
        write!(adds, "(i64.add (local.get $a{i})) ").unwrap();
    }
    let call = if indirect {
        "(call_indirect (type $t) (i32.sub (local.get $n) (i32.const 1)) (i32.const 0))"
    } else {
        "(call $rec (i32.sub (local.get $n) (i32.const 1)))"
    };
    format!(
        r#"(module
          (type $t (func (param i32) (result i64)))
          (table 1 funcref) (elem (i32.const 0) $rec)
          (memory 1) (data (i32.const 0) "\01\02\03\04\05\06\07\08\09")
          (func $rec (export "rec") (type $t) (param $n i32) (result i64) {decls}
            (if (result i64) (i32.eqz (local.get $n))
              (then (i64.const 0))
              (else {sets} {call} {adds} (i64.add (i64.const 1))))))"#
    )
}

fn edge_recursion() {
    let variants = [
        ("l0", 0, false, false),
        ("l4", 4, false, false),
        ("l16", 16, false, false),
        ("l64", 64, false, false),
        ("l256", 256, false, false),
        ("indirect-l0", 0, true, false),
        ("loaded-l1", 1, false, true),
        ("loaded-l4", 4, false, true),
        ("loaded-l16", 16, false, true),
        ("loaded-l64", 64, false, true),
        ("loaded-l256", 256, false, true),
    ];
    for (name, locals, indirect, loaded) in variants {
        let module = build(&wat(&recursion_wat(locals, indirect, loaded))).unwrap();
        let depth = |n: i32, gas: u64| {
            start(&module).unwrap().call("rec", &[Value::I32(n)], gas, false)
        };
        let shallow: Vec<Json> =
            [0, 1, 10, 100, 1000].map(|n| depth(n, AMPLE_GAS)).into();
        emit_digest("edge", &format!("recursion/{name}/shallow"), &shallow);

        // Deepest recursion that returns with gas to spare.
        let (mut ok, mut fail) = (0, 1 << 22);
        assert_ne!(depth(fail, AMPLE_GAS)["outcome"], "ok");
        while fail - ok > 1 {
            let mid = ok + (fail - ok) / 2;
            if depth(mid, AMPLE_GAS)["outcome"] == "ok" {
                ok = mid;
            } else {
                fail = mid;
            }
        }
        // The same search on one reused instance, as a repeatability check.
        let mut vm = start(&module).unwrap();
        let reused = (ok - 2..=ok + 2)
            .map(|n| vm.call("rec", &[Value::I32(n)], AMPLE_GAS, false))
            .filter(|call| call["outcome"] == "ok")
            .count() as i32;
        emit(
            "edge",
            &format!("recursion/{name}/max-depth"),
            json!({
                "outcome": "measured",
                "max_ok_depth": ok,
                "max_ok_depth_reused_instance": ok - 3 + reused,
                "at_max": depth(ok, AMPLE_GAS),
                "past_max": depth(ok + 1, AMPLE_GAS),
            }),
        );

        // Unbounded recursion under finite gas: does gas or the stack end it?
        for exponent in 9..=14 {
            let gas = 10u64.pow(exponent);
            emit(
                "edge",
                &format!("recursion/{name}/gas-1e{exponent}"),
                depth(i32::MAX, gas),
            );
        }
    }
}

const LOOP_SWEEP: &str = r#"(module
  (memory (export "memory") 1)
  (global $g (export "progress") (mut i64) (i64.const 0))
  (func (export "run") (param $n i32) (result i64) (local $i i32) (local $acc i64)
    (loop $l
      (global.set $g (i64.add (global.get $g) (i64.const 1)))
      (i64.store (i32.const 0) (global.get $g))
      (local.set $acc (i64.add (local.get $acc) (i64.mul (global.get $g) (i64.const 3))))
      (if (i64.eqz (i64.rem_u (global.get $g) (i64.const 2)))
        (then (local.set $acc (i64.xor (local.get $acc) (i64.const 0x55)))))
      (i64.store (i32.const 8) (local.get $acc))
      (local.set $i (i32.add (local.get $i) (i32.const 1)))
      (br_if $l (i32.lt_u (local.get $i) (local.get $n))))
    (local.get $acc)))"#;

const CALL_SWEEP: &str = r#"(module
  (memory (export "memory") 1)
  (global $g (export "progress") (mut i64) (i64.const 0))
  (func $leaf (param i64) (result i64)
    (global.set $g (i64.add (global.get $g) (i64.const 1)))
    (i64.mul (local.get 0) (i64.const 7)))
  (func $mid (param i64) (result i64)
    (i64.add (call $leaf (local.get 0)) (call $leaf (i64.add (local.get 0) (i64.const 1)))))
  (func (export "run") (param $n i32) (result i64) (local $acc i64)
    (block $out (loop $l
      (br_if $out (i32.eqz (local.get $n)))
      (block $b2 (block $b1 (block $b0
            (br_table $b0 $b1 $b2 (i32.rem_u (local.get $n) (i32.const 3))))
          (local.set $acc (i64.add (local.get $acc) (call $mid (local.get $acc))))
          (br $b2))
        (local.set $acc (i64.xor (local.get $acc) (call $leaf (i64.const 5)))))
      (i64.store (i32.const 0) (local.get $acc))
      (local.set $n (i32.sub (local.get $n) (i32.const 1)))
      (br $l)))
    (local.get $acc)))"#;

/// Runs one call under every gas limit from zero to just past its full
/// cost, in half-operator steps, so the call runs out of gas at each
/// metering point in turn.
fn edge_gas_sweep() {
    for (name, text, n) in [("loop", LOOP_SWEEP, 3), ("call", CALL_SWEEP, 5)] {
        let module = build(&wat(text)).unwrap();
        let args = vec![Value::I32(n)];
        let full = fresh_calls(&module, &[("run", args.clone(), AMPLE_GAS)]);
        let cost = full[0]["gas_used"].as_u64().unwrap();
        let limits: Vec<_> = (0..=cost / (OP_GAS / 2) + 2)
            .flat_map(|step| {
                let limit = step * (OP_GAS / 2);
                [limit, limit + 1]
            })
            .map(|limit| ("run", args.clone(), limit))
            .collect();
        emit("edge", &format!("gas/{name}-full"), full[0].clone());
        emit_digest(
            "edge",
            &format!("gas/{name}-sweep"),
            &fresh_calls(&module, &limits),
        );
    }
}

fn edge_memory() {
    let grow = r#"(module (memory (export "memory") 1)
      (func (export "grow_to_limit") (result i32)
        (loop $l (br_if $l (i32.ne (memory.grow (i32.const 1)) (i32.const -1))))
        (memory.size))
      (func (export "grow") (param i32) (result i32) (memory.grow (local.get 0)))
      (func (export "size") (result i32) (memory.size))
      (func (export "poke") (param i32) (result i32)
        (i32.store8 (local.get 0) (i32.const 0xab)) (i32.load8_u (local.get 0))))"#;
    let module = build(&wat(grow)).unwrap();
    let mut vm = start(&module).unwrap();
    let i = |v: i64| vec![Value::I32(v as i32)];
    let script = [
        ("size", vec![]),
        ("grow", i(0)),
        ("grow", i(512)),
        ("grow", i(65536)),
        ("grow", i(-1)),
        ("grow", i(511)),
        ("size", vec![]),
        ("grow", i(1)),
        ("poke", i(512 * 65536 - 1)),
        ("poke", i(512 * 65536)),
        ("grow_to_limit", vec![]),
    ];
    let calls: Vec<Json> = script
        .iter()
        .map(|(name, args)| vm.call(name, args, AMPLE_GAS, true))
        .collect();
    emit_digest("edge", "memory/grow-script", &calls);
    emit(
        "edge",
        "memory/grow-to-limit",
        fresh_calls(&module, &[("grow_to_limit", vec![], AMPLE_GAS)])[0].clone(),
    );
    // Growth is metered, so the limit can also be gas.
    emit_digest(
        "edge",
        "memory/grow-to-limit-gas",
        &fresh_calls(
            &module,
            &(0..40)
                .map(|step| ("grow_to_limit", vec![], step * 50 * OP_GAS))
                .collect::<Vec<_>>(),
        ),
    );

    for (name, pages) in [
        ("initial-512", "512"),
        ("initial-513", "513"),
        ("initial-65536", "65536"),
        ("max-declared", "1 4"),
    ] {
        let text = format!(
            r#"(module (memory (export "memory") {pages})
              (func (export "grow") (param i32) (result i32) (memory.grow (local.get 0))))"#
        );
        let calls = match build(&wat(&text)) {
            Ok(module) => fresh_calls(
                &module,
                &[("grow", i(1), AMPLE_GAS), ("grow", i(4), AMPLE_GAS)],
            ),
            Err(error) => vec![error],
        };
        emit_digest("edge", &format!("memory/{name}"), &calls);
    }
}

const F64_BITS: &[u64] = &[
    0x0000000000000000, // 0
    0x8000000000000000, // -0
    0x3ff0000000000000, // 1
    0xbff0000000000000, // -1
    0x3fe0000000000000, // 0.5
    0x3ff8000000000000, // 1.5
    0x4004000000000000, // 2.5
    0xc004000000000000, // -2.5
    0xbfeccccccccccccd, // -0.9
    0x7ff0000000000000, // inf
    0xfff0000000000000, // -inf
    0x7ff8000000000000, // quiet NaN
    0xfff8000000000000, // negative quiet NaN
    0x7ff0000000000001, // signaling NaN
    0x7ff8000000000123, // quiet NaN with payload
    0xfff4000000000abc, // negative signaling NaN with payload
    0x0000000000000001, // smallest subnormal
    0x000fffffffffffff, // largest subnormal
    0x0010000000000000, // smallest normal
    0x7fefffffffffffff, // largest finite
    0x41dfffffffc00000, // 2^31 - 1
    0x41e0000000000000, // 2^31
    0xc1e0000000000000, // -2^31
    0xc1e0000000200000, // -2^31 - 1
    0x41efffffffe00000, // 2^32 - 1
    0x41f0000000000000, // 2^32
    0x43e0000000000000, // 2^63
    0xc3e0000000000000, // -2^63
    0x43f0000000000000, // 2^64
    0x400921fb54442d18, // pi
    0x4340000000000001, // 2^53 + 2
    0x3ca0000000000000, // 2^-53
];

fn f32_bits() -> Vec<u32> {
    let mut bits: Vec<u32> = F64_BITS
        .iter()
        .map(|b| (f64::from_bits(*b) as f32).to_bits())
        .filter(|b| !f32::from_bits(*b).is_nan())
        .collect();
    bits.extend([
        0x7fc00000, 0xffc00000, 0x7f800001, 0x7fc00123, 0xffa00abc,
        0x00000001, 0x007fffff, 0x00800000, 0x7f7fffff, 0x4f000000,
        0xcf000000, 0x4f800000, 0x5f000000, 0xdf000000, 0x5f800000,
    ]);
    bits.sort();
    bits.dedup();
    bits
}

const INTS: &[i64] = &[
    0,
    1,
    -1,
    2,
    i32::MAX as i64,
    i32::MIN as i64,
    u32::MAX as i64,
    i64::MAX,
    i64::MIN,
    (1 << 24) + 1,
    (1 << 53) + 1,
    0x7fff_ffff_ffff_fc00,
    0x7fff_ffff_ffff_fdff,
    -((1 << 53) + 1),
    0x0123_4567_89ab_cdef,
];

/// Ways to move a float result before reading its bits. NaN
/// canonicalization must give the same bits on every route.
const ROUTES: &[(&str, &str)] = &[
    ("ret", "X"),
    ("neg", "(F.neg X)"),
    ("local-neg", "(local.set $t X) (F.neg (local.get $t))"),
    ("abs", "(F.abs X)"),
    ("copysign", "(F.copysign X (F.const -1))"),
    ("select", "(select X (F.const 1) (i32.const 1))"),
    ("tee", "(local.tee $t X)"),
    ("global", "(global.set $gF X) (global.get $gF)"),
    ("call", "(call $idF X)"),
    ("add0", "(F.add X (F.const 0))"),
];

fn edge_float() {
    let binary = ["add", "sub", "mul", "div", "min", "max", "copysign"];
    let unary = ["sqrt", "ceil", "floor", "trunc", "nearest", "abs", "neg"];
    let compare = ["eq", "ne", "lt", "gt", "le", "ge"];
    let f32s = f32_bits();

    for (f, i, other) in [("f64", "i64", "f32"), ("f32", "i32", "f64")] {
        let mut funcs = String::new();
        let a = format!("({f}.reinterpret_{i} (local.get 0))");
        let b = format!("({f}.reinterpret_{i} (local.get 1))");
        let mut names: Vec<(String, usize)> = Vec::new();
        let mut add = |name: String, arity: usize, expr: String, memory: bool| {
            let params = [i; 3][..arity].join(" ");
            let body = if memory {
                format!("({f}.store (i32.const 0) {expr}) ({i}.load (i32.const 0))")
            } else {
                format!("({i}.reinterpret_{f} {expr})")
            };
            write!(
                funcs,
                "(func (export \"{name}\") (param {params}) (result {i}) (local $t {f}) {body})\n"
            )
            .unwrap();
            names.push((name, arity));
        };
        let routed = |route: &str, expr: &str| {
            route.replace('X', expr).replace("F.", &format!("{f}.")).replace("$gF", "$g").replace("$idF", "$id")
        };
        for op in binary {
            let expr = format!("({f}.{op} {a} {b})");
            for (route, template) in ROUTES {
                add(format!("{op}/{route}"), 2, routed(template, &expr), false);
            }
            add(format!("{op}/memory"), 2, expr, true);
        }
        for op in unary {
            let expr = format!("({f}.{op} {a})");
            for (route, template) in [ROUTES[0], ROUTES[1], ROUTES[5]] {
                add(format!("{op}/{route}"), 1, routed(template, &expr), false);
            }
            add(format!("{op}/memory"), 1, expr, true);
        }
        // No arithmetic: the payload must pass through unchanged.
        for (route, template) in ROUTES.iter().filter(|(name, _)| *name != "add0") {
            add(format!("pass/{route}"), 1, routed(template, &a), false);
        }
        add("pass/memory".into(), 1, a.clone(), true);
        let convert = if f == "f64" { "promote_f32" } else { "demote_f64" };
        let back = if f == "f64" { "demote_f64" } else { "promote_f32" };
        add(
            "roundtrip".into(),
            1,
            format!("({f}.{convert} ({other}.{back} {a}))"),
            false,
        );
        let c = format!("({f}.reinterpret_{i} (local.get 2))");
        add("muladd".into(), 3, format!("({f}.add ({f}.mul {a} {b}) {c})"), false);
        for op in compare {
            write!(
                funcs,
                "(func (export \"{op}\") (param {i} {i}) (result i32) ({f}.{op} {a} {b}))\n"
            )
            .unwrap();
            names.push((op.into(), 2));
        }
        // Float values crossing the host boundary directly.
        write!(
            funcs,
            "(func (export \"host/div\") (param {f} {f}) (result {f}) ({f}.div (local.get 0) (local.get 1)))\n\
             (func (export \"host/pass\") (param {f} {f}) (result {f}) (local.get 0))\n"
        )
        .unwrap();
        let text = format!(
            "(module (memory 1) (global $g (mut {f}) ({f}.const 0))\n\
             (func $id (param {f}) (result {f}) (local.get 0))\n{funcs})"
        );
        let mut vm = start(&build(&wat(&text)).unwrap()).unwrap();

        let inputs: Vec<u64> = if f == "f64" {
            F64_BITS.to_vec()
        } else {
            f32s.iter().map(|b| *b as u64).collect()
        };
        let bits = |v: u64| {
            if f == "f64" {
                Value::I64(v as i64)
            } else {
                Value::I32(v as i32)
            }
        };
        let float = |v: u64| {
            if f == "f64" {
                Value::F64(f64::from_bits(v))
            } else {
                Value::F32(f32::from_bits(v as u32))
            }
        };
        names.push(("host/div".into(), 0));
        names.push(("host/pass".into(), 0));
        for (name, arity) in names {
            let mut calls = Vec::new();
            for x in &inputs {
                match arity {
                    1 => calls.push(vm.call(&name, &[bits(*x)], AMPLE_GAS, false)),
                    3 => {
                        for y in &inputs {
                            let z = inputs[(*x ^ *y) as usize % inputs.len()];
                            calls.push(vm.call(
                                &name,
                                &[bits(*x), bits(*y), bits(z)],
                                AMPLE_GAS,
                                false,
                            ));
                        }
                    }
                    _ => {
                        for y in &inputs {
                            let args = if arity == 0 {
                                [float(*x), float(*y)]
                            } else {
                                [bits(*x), bits(*y)]
                            };
                            calls.push(vm.call(&name, &args, AMPLE_GAS, false));
                        }
                    }
                }
            }
            emit_digest("edge", &format!("float/{f}.{name}"), &calls);
        }
    }

    // Conversions between integers and floats, trapping and saturating.
    let mut funcs = String::new();
    let mut names = Vec::new();
    for f in ["f32", "f64"] {
        let fi = if f == "f64" { "i64" } else { "i32" };
        for i in ["i32", "i64"] {
            for sign in ["s", "u"] {
                for op in ["trunc", "trunc_sat"] {
                    write!(funcs, "(func (export \"{i}.{op}_{f}_{sign}\") (param {fi}) (result {i}) ({i}.{op}_{f}_{sign} ({f}.reinterpret_{fi} (local.get 0))))\n").unwrap();
                    names.push((format!("{i}.{op}_{f}_{sign}"), f, true));
                }
                write!(funcs, "(func (export \"{f}.convert_{i}_{sign}\") (param {i}) (result {fi}) ({fi}.reinterpret_{f} ({f}.convert_{i}_{sign} (local.get 0))))\n").unwrap();
                names.push((format!("{f}.convert_{i}_{sign}"), i, false));
            }
        }
    }
    let mut vm = start(&build(&wat(&format!("(module {funcs})"))).unwrap()).unwrap();
    for (name, input, from_float) in names {
        let args: Vec<Value> = match (from_float, input) {
            (true, "f64") => F64_BITS.iter().map(|b| Value::I64(*b as i64)).collect(),
            (true, _) => f32s.iter().map(|b| Value::I32(*b as i32)).collect(),
            (false, "i64") => INTS.iter().map(|v| Value::I64(*v)).collect(),
            (false, _) => INTS.iter().map(|v| Value::I32(*v as i32)).collect(),
        };
        let calls: Vec<Json> = args
            .iter()
            .map(|arg| vm.call(&name, &[arg.clone()], AMPLE_GAS, false))
            .collect();
        emit_digest("edge", &format!("convert/{name}"), &calls);
    }
}

fn edge_traps() {
    let mut funcs = String::new();
    let mut calls: Vec<(String, Vec<Value>)> = Vec::new();
    let i32s = |values: &[i64]| -> Vec<Value> {
        values.iter().map(|v| Value::I32(*v as i32)).collect()
    };
    let i64s = |values: &[i64]| -> Vec<Value> {
        values.iter().map(|v| Value::I64(*v)).collect()
    };

    for ty in ["i32", "i64"] {
        for op in ["div_s", "div_u", "rem_s", "rem_u"] {
            write!(funcs, "(func (export \"{ty}.{op}\") (param {ty} {ty}) (result {ty}) ({ty}.{op} (local.get 0) (local.get 1)))\n").unwrap();
            let min = if ty == "i32" { i32::MIN as i64 } else { i64::MIN };
            for pair in [[7, 0], [0, 0], [min, -1], [min, 0], [-7, 2], [min, 1], [-1, -1]] {
                let args = if ty == "i32" { i32s(&pair) } else { i64s(&pair) };
                calls.push((format!("{ty}.{op}"), args));
            }
        }
    }

    // Loads and stores at and past the end of a one-page memory.
    let accesses = [
        ("i32.load", 4, "i32"),
        ("i64.load", 8, "i64"),
        ("i32.load8_u", 1, "i32"),
        ("i32.load16_s", 2, "i32"),
        ("i64.load32_u", 4, "i64"),
        ("f32.load", 4, "f32"),
        ("f64.load", 8, "f64"),
        ("i32.store", 4, "i32"),
        ("i64.store", 8, "i64"),
        ("i32.store8", 1, "i32"),
        ("i64.store16", 2, "i64"),
        ("f64.store", 8, "f64"),
    ];
    for (op, size, ty) in accesses {
        for offset in [0u32, 65532, 0x8000_0000, 0xffff_ffff] {
            let name = format!("{op}+{offset}");
            if op.contains("store") {
                write!(funcs, "(func (export \"{name}\") (param i32) ({op} offset={offset} (local.get 0) ({ty}.const 1)))\n").unwrap();
            } else {
                write!(funcs, "(func (export \"{name}\") (param i32) (result {ty}) ({op} offset={offset} (local.get 0)))\n").unwrap();
            }
            let end = 65536i64 - offset as i64 - size;
            for address in [0, end - 1, end, end + 1, 65535, 65536, 0x7fff_ffff, 0xffff_ffff] {
                calls.push((name.clone(), i32s(&[address])));
            }
        }
    }

    funcs.push_str(
        r#"
        (type $unary (func (param i32) (result i32)))
        (type $nullary (func (result i32)))
        (table 4 funcref)
        (elem (i32.const 0) $double $seven)
        (global $g (export "progress") (mut i32) (i32.const 0))
        (func $double (type $unary) (i32.mul (local.get 0) (i32.const 2)))
        (func $seven (type $nullary) (i32.const 7))
        (func (export "indirect") (param i32) (result i32)
          (call_indirect (type $unary) (i32.const 21) (local.get 0)))
        (func (export "unreachable") (unreachable))
        (func (export "unreachable_after_writes") (param i32) (result i32)
          (global.set $g (i32.const 1))
          (i32.store (i32.const 16) (i32.const 0x11111111))
          (if (local.get 0) (then (unreachable)))
          (global.set $g (i32.const 2))
          (i32.store (i32.const 20) (i32.const 0x22222222))
          (i32.const 9))
        (func $deep (param i32) (result i32)
          (if (result i32) (local.get 0)
            (then (call $deep (i32.sub (local.get 0) (i32.const 1))))
            (else (global.set $g (i32.const 3)) (i32.div_u (i32.const 1) (i32.const 0)))))
        (func (export "trap_in_nested_call") (param i32) (result i32)
          (i32.store (i32.const 24) (local.get 0))
          (call $deep (local.get 0)))
        (func (export "store_then_oob") (param i32) (result i32)
          (i32.store (i32.const 32) (i32.const 0x33333333))
          (i32.store (local.get 0) (i32.const 0x44444444))
          (i32.const 1))
        (func (export "unaligned") (param i32) (result i64)
          (i64.store align=1 (local.get 0) (i64.const 0x0102030405060708))
          (i64.load align=1 (local.get 0)))
        "#,
    );
    for index in [0, 1, 2, 3, 4, -1] {
        calls.push(("indirect".into(), i32s(&[index])));
    }
    calls.push(("unreachable".into(), vec![]));
    for arg in [0, 1] {
        calls.push(("unreachable_after_writes".into(), i32s(&[arg])));
    }
    for depth in [0, 1, 100] {
        calls.push(("trap_in_nested_call".into(), i32s(&[depth])));
    }
    for address in [100, 65533, 65536] {
        calls.push(("store_then_oob".into(), i32s(&[address])));
    }
    for address in [1, 65528, 65529] {
        calls.push(("unaligned".into(), i32s(&[address])));
    }

    let text = format!("(module (memory (export \"memory\") 1)\n{funcs})");
    let module = build(&wat(&text)).unwrap();
    for (name, args) in calls {
        let case = format!(
            "trap/{name}({})",
            args.iter().map(show).collect::<Vec<_>>().join(",")
        );
        // Ample gas, then a limit that ends the call near the trap.
        let ample = fresh_calls(&module, &[(&name, args.clone(), AMPLE_GAS)]);
        let used = ample[0]["gas_used"].as_u64().unwrap();
        let near: Vec<_> = (0..=used / OP_GAS + 1)
            .map(|step| (name.as_str(), args.clone(), step * OP_GAS))
            .collect();
        emit("edge", &case, ample[0].clone());
        emit_digest("edge", &format!("{case}/gas"), &fresh_calls(&module, &near));
    }

    let start_traps = r#"(module (memory (export "memory") 1)
      (func $s (unreachable)) (start $s) (func (export "f") (result i32) (i32.const 1)))"#;
    let outcome = match build(&wat(start_traps)).and_then(|m| start(&m).map(|_| ())) {
        Ok(()) => json!({"outcome": "ok"}),
        Err(error) => error,
    };
    emit("edge", "trap/start-function", outcome);
}

fn edge_big() {
    let mut cases: Vec<(&str, String, Vec<Vec<Value>>)> = Vec::new();
    let i32s = |values: &[i32]| -> Vec<Vec<Value>> {
        values.iter().map(|v| vec![Value::I32(*v)]).collect()
    };

    let mut body = String::from("local.get 0 local.get 1 i64.div_u local.set 0 ");
    for _ in 0..100_000 {
        body.push_str("local.get 0 i64.const 1 i64.add local.set 0 ");
    }
    cases.push((
        "straight-line-300k-ops",
        format!("(module (func (export \"f\") (param i64 i64) (result i64) {body} local.get 0))"),
        vec![
            vec![Value::I64(100), Value::I64(2)],
            vec![Value::I64(100), Value::I64(0)],
        ],
    ));

    let depth = 2000;
    let mut nest = String::new();
    for level in 0..depth {
        write!(nest, "(block $b{level} ").unwrap();
    }
    let targets: String = (0..depth).rev().map(|l| format!("$b{l} ")).collect();
    write!(nest, "(br_table {targets} (local.get 0))").unwrap();
    for level in (0..depth).rev() {
        write!(nest, ") (local.set 1 (i32.add (local.get 1) (i32.const {})))", level + 1).unwrap();
    }
    cases.push((
        "nested-blocks-2000",
        format!("(module (func (export \"f\") (param i32) (result i32) (local i32) {nest} (local.get 1)))"),
        i32s(&[0, 1, 2, 999, 1998, 1999, 2000, -1]),
    ));

    let mut ifs = String::from("(local.get 0)");
    for level in 0..500 {
        ifs = format!(
            "(if (result i32) (i32.gt_u (local.get 0) (i32.const {level})) (then (i32.add (i32.const 1) {ifs})) (else (i32.const {level})))"
        );
    }
    cases.push((
        "nested-ifs-500",
        format!("(module (func (export \"f\") (param i32) (result i32) {ifs}))"),
        i32s(&[0, 1, 250, 499, 500, 501, -1]),
    ));

    let count = 5000;
    let mut locals = String::from("(local");
    let mut sets = String::new();
    let mut sum = String::from("(i64.const 0)");
    for index in 0..count {
        locals.push_str(" i64");
        write!(sets, "(local.set {} (i64.mul (local.get 0) (i64.const {}))) ", index + 1, index + 3).unwrap();
        sum = format!("(i64.xor (i64.rotl {sum} (i64.const 7)) (local.get {}))", index + 1);
    }
    cases.push((
        "locals-5000",
        format!("(module (func (export \"f\") (param i64) (result i64) {locals}) {sets} {sum}))"),
        vec![vec![Value::I64(1)], vec![Value::I64(-0x1234_5678_9abc)]],
    ));

    // 64 parameters of mixed types passed through a call, 16 results back.
    let types = ["i32", "i64", "f32", "f64"];
    let params: String = (0..64).map(|p| format!("{} ", types[p % 4])).collect();
    let gets: String = (0..64).map(|p| format!("(local.get {p}) ")).collect();
    let consts: String = (0..64)
        .map(|p| format!("({}.const {}) ", types[p % 4], p * 3 + 1))
        .collect();
    let results: String = (0..16).map(|p| format!("{} ", types[p % 4])).collect();
    let picks: String = (0..16).map(|p| format!("(local.get {}) ", 63 - p * 4 - (3 - p % 4))).collect();
    cases.push((
        "params-64-results-16",
        format!(
            "(module (func $callee (param {params}) (result {results}) {picks})\n\
             (func $relay (param {params}) (result {results}) (call $callee {gets}))\n\
             (func (export \"f\") (result {results}) (call $relay {consts})))"
        ),
        vec![vec![]],
    ));

    let arms = 4096;
    let mut table = String::new();
    for arm in 0..arms {
        write!(table, "(block $c{arm} ").unwrap();
    }
    let labels: String = (0..arms).rev().map(|a| format!("$c{a} ")).collect();
    write!(table, "(br_table {labels} (local.get 0))").unwrap();
    for arm in (0..arms).rev() {
        write!(table, ") (return (i32.const {}))", arm * 7).unwrap();
    }
    cases.push((
        "br-table-4096",
        format!("(module (func (export \"f\") (param i32) (result i32) {table} (i32.const -1)))"),
        i32s(&[0, 1, 4094, 4095, 4096, i32::MAX, -1]),
    ));

    let chain = 3000;
    let mut funcs = String::new();
    for index in 0..chain {
        write!(funcs, "(func $f{index} (param i64) (result i64) (call $f{} (i64.add (local.get 0) (i64.const {index}))))\n", index + 1).unwrap();
    }
    cases.push((
        "call-chain-3000-functions",
        format!("(module {funcs} (func $f{chain} (param i64) (result i64) (local.get 0)) (export \"f\" (func $f0)))"),
        vec![vec![Value::I64(1)]],
    ));

    // Many parameters and many results in one signature, where both spill
    // to the stack.
    for params in [1, 4, 7, 8, 9, 10, 12, 16, 32, 64] {
        for results in [1, 2, 8, 9, 10, 12, 16] {
            let types = "i64 ".repeat(params);
            let returns = "i64 ".repeat(results);
            let consts: String =
                (0..params).map(|p| format!("(i64.const {}) ", p * 3 + 1)).collect();
            let gets: String =
                (0..params).map(|p| format!("(local.get {p}) ")).collect();
            let picks: String = (0..results)
                .map(|r| format!("(local.get {}) ", (r * 7 + params - 1) % params))
                .collect();
            cases.push((
                "spill",
                format!(
                    "(module (func $callee (param {types}) (result {returns}) {picks})\n\
                     (func $relay (param {types}) (result {returns}) (call $callee {gets}))\n\
                     (func (export \"f\") (result {returns}) (call $relay {consts}))\n\
                     (func (export \"direct\") (param {types}) (result {returns}) (call $callee {gets})))"
                ),
                vec![(0..params).map(|p| Value::I64(p as i64 * 3 + 1)).collect()],
            ));
        }
    }

    // Results past the return registers travel through memory. `direct`
    // returns them to the host, `relayed` through one more Wasm call, and
    // `summed` consumes them inside Wasm.
    for ty in ["i32", "i64", "f32", "f64"] {
        for count in 1..=20 {
            let results = format!("{ty} ").repeat(count);
            let consts: String = (0..count)
                .map(|r| format!("({ty}.const {}) ", r * 5 + 2))
                .collect();
            let adds = format!("{ty}.add ").repeat(count - 1);
            cases.push((
                "results",
                format!(
                    "(module (func $direct (export \"f\") (result {results}) {consts})\n\
                     (func (export \"relayed\") (result {results}) (call $direct))\n\
                     (func (export \"summed\") (result {ty}) (call $direct) {adds}))"
                ),
                vec![],
            ));
        }
    }

    for (name, text, argument_sets) in cases {
        if name == "spill" {
            let module = build(&wat(&text)).unwrap();
            let args = argument_sets[0].clone();
            let calls = fresh_calls(
                &module,
                &[("f", vec![], AMPLE_GAS), ("direct", args.clone(), AMPLE_GAS)],
            );
            let shape = format!("p{}-r{}", args.len(), calls[0]["result"].as_array().map_or(0, Vec::len));
            for call in calls {
                emit("edge", &format!("big/spill-{shape}/{}", call["fn"].as_str().unwrap()), call);
            }
            continue;
        }
        if name == "results" {
            let module = build(&wat(&text)).unwrap();
            let calls = ["f", "relayed", "summed"].map(|f| (f, vec![], AMPLE_GAS));
            let calls = fresh_calls(&module, &calls);
            let shape = format!("{}x{}", calls[2]["result"][0].as_str().unwrap().split(':').next().unwrap(), calls[0]["result"].as_array().unwrap().len());
            for call in calls {
                emit("edge", &format!("big/results-{shape}/{}", call["fn"].as_str().unwrap()), call);
            }
            continue;
        }
        let calls = match build(&wat(&text)) {
            Ok(module) => fresh_calls(
                &module,
                &argument_sets
                    .into_iter()
                    .map(|args| ("f", args, AMPLE_GAS))
                    .collect::<Vec<_>>(),
            ),
            Err(error) => vec![error],
        };
        for (index, call) in calls.into_iter().enumerate() {
            emit("edge", &format!("big/{name}#{index}"), call);
        }
    }
}

/// A trap must not change floating-point behavior for later calls. The
/// probes read NaN bits that depend on the control register.
fn edge_fp_state() {
    let text = r#"(module (memory (export "memory") 1)
      (func (export "store_f64") (param i32 f64 f64)
        (f64.store (local.get 0) (f64.div (local.get 1) (local.get 2))))
      (func (export "store_f32") (param i32 f32 f32)
        (f32.store (local.get 0) (f32.div (local.get 1) (local.get 2))))
      (func (export "demote") (param i64) (result i32)
        (i32.reinterpret_f32 (f32.demote_f64 (f64.reinterpret_i64 (local.get 0)))))
      (func (export "promote") (param i32) (result i64)
        (i64.reinterpret_f64 (f64.promote_f32 (f32.reinterpret_i32 (local.get 0))))))"#;
    let module = build(&wat(text)).unwrap();
    let probes = |label: &str| {
        let mut vm = start(&module).unwrap();
        let calls = [
            vm.call("demote", &[Value::I64(0x7ff8000000000123)], AMPLE_GAS, false),
            vm.call("demote", &[Value::I64(0xfff4000000000abcu64 as i64)], AMPLE_GAS, false),
            vm.call("promote", &[Value::I32(0x7fc00123)], AMPLE_GAS, false),
            vm.call("promote", &[Value::I32(0xffa00abcu32 as i32)], AMPLE_GAS, false),
        ];
        emit_digest_with(
            "edge",
            &format!("fp-state/probes-{label}"),
            &calls,
            json!({"results": calls.iter().map(|c| c["result"][0].clone()).collect::<Vec<_>>()}),
        );
    };
    probes("before");
    let traps = [
        ("store_f64", vec![Value::I32(65536), Value::F64(1.0), Value::F64(3.0)]),
        ("store_f64", vec![Value::I32(-1), Value::F64(0.0), Value::F64(0.0)]),
        ("store_f32", vec![Value::I32(65533), Value::F32(1.0), Value::F32(3.0)]),
    ];
    for (index, (name, args)) in traps.iter().enumerate() {
        let mut vm = start(&module).unwrap();
        emit(
            "edge",
            &format!("fp-state/trap-{index}-{name}"),
            vm.call(name, args, AMPLE_GAS, false),
        );
        probes(&format!("after-trap-{index}"));
    }

    // The same trap in a start function, which runs during instantiation.
    let in_start = r#"(module (memory (export "memory") 1)
      (func $s (f64.store (i32.const 65536) (f64.div (f64.const 1) (f64.const 3))))
      (start $s))"#;
    let outcome = match build(&wat(in_start)).and_then(|m| start(&m).map(|_| ())) {
        Ok(()) => json!({"outcome": "ok"}),
        Err(error) => error,
    };
    emit("edge", "fp-state/trap-in-start-function", outcome);

    // What a node does: nothing undoes the change, so later calls on new
    // instances compute with it.
    let control = fp_control();
    KEEP_FP_LEAK.store(true, Ordering::Relaxed);
    let (name, args) = &traps[0];
    start(&module).unwrap().call(name, args, AMPLE_GAS, false);
    probes("after-trap-left-in-place");
    KEEP_FP_LEAK.store(false, Ordering::Relaxed);
    set_fp_control(control);
}

// ---------------------------------------------------------------- fuzz

fn fuzz_module(seed: u64, floats: bool) -> Vec<u8> {
    let mut rng = StdRng::seed_from_u64(seed);
    let mut raw = vec![0u8; rng.gen_range(1024..32768)];
    rng.fill_bytes(&mut raw);
    let mut config = wasm_smith::Config::default();
    // Features the node's gatekeeper rejects would only test the rejection.
    config.bulk_memory_enabled = false;
    config.reference_types_enabled = false;
    config.simd_enabled = false;
    config.relaxed_simd_enabled = false;
    config.threads_enabled = false;
    config.exceptions_enabled = false;
    config.gc_enabled = false;
    config.tail_call_enabled = false;
    config.memory64_enabled = false;
    config.extended_const_enabled = false;
    config.allow_floats = floats;
    config.max_imports = 0;
    config.max_memories = 1;
    config.max_memory32_bytes = 64 * 65536;
    config.max_table_elements = 10_000;
    config.min_funcs = 4;
    config.max_funcs = 40;
    config.export_everything = true;
    config.max_instructions = [100, 400, 2000][seed as usize % 3];
    config.max_nesting_depth = [10, 30][seed as usize % 2];
    wasm_smith::Module::new(config, &mut Unstructured::new(&raw))
        .unwrap()
        .to_bytes()
}

fn fuzz(first: u64, count: u64, floats: bool) {
    let suite = if floats { "fuzz" } else { "fuzz-int" };
    for seed in first..first + count {
        let wasm = fuzz_module(seed, floats);
        let leaks_before = FP_LEAKS.load(Ordering::Relaxed);
        let mut calls = Vec::new();
        let mut functions = 0;
        match build(&wasm).and_then(|module| start(&module)) {
            Err(error) => calls.push(error),
            Ok(mut vm) => {
                let mut rng = StdRng::seed_from_u64(seed ^ 0x5eed);
                let exports: Vec<_> = vm
                    .instance
                    .exports
                    .iter()
                    .filter_map(|(name, export)| match export {
                        Extern::Function(f) => {
                            Some((name.clone(), f.ty(&vm.store)))
                        }
                        _ => None,
                    })
                    .collect();
                functions = exports.len();
                for (name, ty) in exports {
                    let args: Vec<Value> = ty
                        .params()
                        .iter()
                        .map(|param| {
                            let bits: u64 = if rng.gen_bool(0.5) {
                                rng.gen_range(0..16)
                            } else {
                                rng.gen()
                            };
                            match param {
                                Type::I32 => Value::I32(bits as i32),
                                Type::I64 => Value::I64(bits as i64),
                                Type::F32 => Value::F32(f32::from_bits(bits as u32)),
                                Type::F64 => Value::F64(f64::from_bits(bits)),
                                other => panic!("unexpected parameter {other:?}"),
                            }
                        })
                        .collect();
                    // About 17,000 operators: enough to run real code, low
                    // enough that runaway recursion ends on gas, not stack.
                    calls.push(vm.call(&name, &args, 2_000_000_000, true));
                }
            }
        }
        let stack = calls
            .iter()
            .filter(|call| call["trap"] == "stk_ovf")
            .count();
        emit_digest_with(
            suite,
            &format!("seed-{seed}"),
            &calls,
            json!({
                "module_sha256": sha(&wasm),
                "wasm_bytes": wasm.len(),
                "functions": functions,
                "stack_overflows": stack,
                "fp_control_leaks": FP_LEAKS.load(Ordering::Relaxed) - leaks_before,
            }),
        );
    }
}

// ----------------------------------------------------------- contracts

type TestCache = Cache<MockApi, MockStorage, MockQuerier>;

struct Contract<'a> {
    cache: &'a TestCache,
    checksum: cosmwasm_vm::Checksum,
    backend: Option<cosmwasm_vm::Backend<MockApi, MockStorage, MockQuerier>>,
}

impl Contract<'_> {
    /// One VM call through the cache, as the node makes it. Returns the
    /// record and the raw response.
    fn call(
        &mut self,
        entry: &str,
        sender: &str,
        msg: &[u8],
        gas_limit: u64,
    ) -> (Json, Option<Vec<u8>>) {
        let options = InstanceOptions {
            gas_limit,
            print_debug: false,
        };
        let backend = self.backend.take().unwrap();
        let mut instance = self
            .cache
            .get_instance(&self.checksum, backend, options)
            .unwrap();
        let env = to_vec(&mock_env()).unwrap();
        let info = to_vec(&mock_info(sender, &coins(1000, "earth"))).unwrap();
        let result = match entry {
            "instantiate" => call_instantiate_raw(&mut instance, &env, &info, msg),
            "execute" => call_execute_raw(&mut instance, &env, &info, msg),
            "query" => call_query_raw(&mut instance, &env, msg),
            other => panic!("unknown entry point {other}"),
        };
        let gas = instance.create_gas_report();
        let records = instance
            .with_storage(|storage| {
                let iterator = storage.scan(None, None, Order::Ascending).0.unwrap();
                Ok(storage.all(iterator).0.unwrap())
            })
            .unwrap();
        let mut record = json!({
            "entry": entry,
            "msg_sha256": sha(msg),
            "gas_limit": gas.limit,
            "gas_left": gas.remaining,
            "gas_used_internally": gas.used_internally,
            "gas_used_externally": gas.used_externally,
            "memory_pages": instance.memory_pages(),
            "storage_entries": records.len(),
            "storage_sha256": sha(format!("{records:?}").as_bytes()),
        });
        let response = match result {
            Ok(response) => {
                record["outcome"] = "ok".into();
                record["response_bytes"] = response.len().into();
                record["response_sha256"] = sha(&response).into();
                if response.len() <= 300 {
                    record["response"] =
                        String::from_utf8_lossy(&response).into_owned().into();
                }
                Some(response)
            }
            Err(error) => {
                let debug = format!("{error:?}");
                record["outcome"] = "error".into();
                record["error_kind"] = debug
                    .split(|c: char| !c.is_alphanumeric())
                    .next()
                    .unwrap()
                    .into();
                record["error"] = error.to_string().into();
                None
            }
        };
        self.backend = instance.recycle();
        (record, response)
    }
}

const NORMAL_GAS: u64 = 10_000_000_000_000;
const LOOP_GAS: u64 = 100_000_000_000;

fn junk_messages() -> Vec<(&'static str, Vec<u8>)> {
    vec![
        ("empty-object", b"{}".to_vec()),
        ("not-json", b"not json".to_vec()),
        ("empty", Vec::new()),
        ("unknown-variant", br#"{"no_such_message":{"a":1}}"#.to_vec()),
        ("deep-arrays", [vec![b'['; 5000], vec![b']'; 5000]].concat()),
        (
            "long-string",
            format!(r#"{{"k":"{}"}}"#, "x".repeat(200_000)).into_bytes(),
        ),
        ("float-number", br#"{"amount":1.5e300}"#.to_vec()),
    ]
}

fn script(name: &str) -> Vec<(&'static str, &'static str, String, u64)> {
    let s = |entry, sender, msg: &str, gas| (entry, sender, msg.to_string(), gas);
    if name.starts_with("hackatom") {
        vec![
            s("instantiate", "creator", r#"{"verifier":"verifies","beneficiary":"benefits"}"#, NORMAL_GAS),
            s("query", "", r#"{"verifier":{}}"#, NORMAL_GAS),
            s("query", "", r#"{"other_balance":{"address":"benefits"}}"#, NORMAL_GAS),
            s("query", "", r#"{"recurse":{"depth":0,"work":50}}"#, NORMAL_GAS),
            s("query", "", r#"{"get_int":{}}"#, NORMAL_GAS),
            s("execute", "creator", r#"{"release":{}}"#, NORMAL_GAS),
            s("execute", "verifies", r#"{"release":{}}"#, NORMAL_GAS),
            s("execute", "verifies", r#"{"user_errors_in_api_calls":{}}"#, NORMAL_GAS),
            s("execute", "verifies", r#"{"allocate_large_memory":{"pages":100}}"#, NORMAL_GAS),
            s("execute", "verifies", r#"{"allocate_large_memory":{"pages":1000}}"#, NORMAL_GAS),
            s("execute", "verifies", r#"{"panic":{}}"#, NORMAL_GAS),
            s("execute", "verifies", r#"{"cpu_loop":{}}"#, LOOP_GAS),
            s("execute", "verifies", r#"{"cpu_loop":{}}"#, LOOP_GAS + 1_234_567),
            s("execute", "verifies", r#"{"storage_loop":{}}"#, LOOP_GAS),
            s("execute", "verifies", r#"{"memory_loop":{}}"#, LOOP_GAS * 100),
        ]
    } else if name.starts_with("cyberpunk") {
        vec![
            s("instantiate", "creator", "{}", NORMAL_GAS),
            s("query", "", r#"{"mirror_env":{}}"#, NORMAL_GAS),
            s("query", "", r#"{"denoms":{}}"#, NORMAL_GAS),
            s("query", "", r#"{"denom":{"denom":"earth"}}"#, NORMAL_GAS),
            s("execute", "user", r#"{"noop":{}}"#, NORMAL_GAS),
            s("execute", "user", r#"{"mirror_env":{}}"#, NORMAL_GAS),
            s("execute", "user", r#"{"debug":{}}"#, NORMAL_GAS),
            s("execute", "user", r#"{"argon2":{"mem_cost":256,"time_cost":3}}"#, NORMAL_GAS * 100),
            s("execute", "user", r#"{"argon2":{"mem_cost":4096,"time_cost":5}}"#, NORMAL_GAS * 100),
            s("execute", "user", r#"{"argon2":{"mem_cost":4096,"time_cost":5}}"#, NORMAL_GAS / 10),
            s("execute", "user", r#"{"allocate_large_memory":{"pages":100}}"#, NORMAL_GAS),
            s("execute", "user", r#"{"allocate_large_memory":{"pages":1000}}"#, NORMAL_GAS),
            s("execute", "user", r#"{"panic":{}}"#, NORMAL_GAS),
            s("execute", "user", r#"{"unreachable":{}}"#, NORMAL_GAS),
            s("execute", "user", r#"{"cpu_loop":{}}"#, LOOP_GAS),
            s("execute", "user", r#"{"storage_loop":{}}"#, LOOP_GAS),
            s("execute", "user", r#"{"message_loop":{}}"#, LOOP_GAS),
            s("execute", "user", r#"{"memory_loop":{}}"#, LOOP_GAS * 100),
        ]
    } else if name.starts_with("floaty") {
        vec![
            s("instantiate", "creator", "{}", NORMAL_GAS),
            s("instantiate", "creator", r#"{"verifier":"verifies","beneficiary":"benefits"}"#, NORMAL_GAS),
            s("query", "", r#"{"verifier":{}}"#, NORMAL_GAS),
            s("execute", "verifies", r#"{"release":{}}"#, NORMAL_GAS),
        ]
    } else if name.starts_with("ibc_reflect") {
        vec![s("instantiate", "creator", r#"{"reflect_code_id":7}"#, NORMAL_GAS)]
    } else {
        vec![]
    }
}

/// Contract floaty lists every float instruction, makes arguments from a
/// seed, and runs the instruction. All three steps execute in the VM.
fn floaty_instructions(contract: &mut Contract, name: &str) {
    let unwrap = |response: Option<Vec<u8>>| -> Option<Binary> {
        let result: ContractResult<Binary> =
            cosmwasm_std::from_json(response?).ok()?;
        result.into_result().ok()
    };
    let (record, response) =
        contract.call("query", "", br#"{"instructions":{}}"#, NORMAL_GAS);
    emit("contracts", &format!("{name}/query-instructions"), record);
    let Some(list) = unwrap(response) else { return };
    let instructions: Vec<String> = cosmwasm_std::from_json(list).unwrap();
    for instruction in instructions {
        let mut calls = Vec::new();
        for seed in 0..100 {
            let msg = format!(
                r#"{{"random_args_for":{{"instruction":"{instruction}","seed":{seed}}}}}"#
            );
            let (record, response) =
                contract.call("query", "", msg.as_bytes(), NORMAL_GAS);
            calls.push(record);
            let Some(args) = unwrap(response) else { continue };
            let msg = format!(
                r#"{{"run":{{"instruction":"{instruction}","args":{}}}}}"#,
                String::from_utf8(args.into()).unwrap()
            );
            calls.push(contract.call("query", "", msg.as_bytes(), NORMAL_GAS).0);
        }
        emit_digest("contracts", &format!("{name}/float/{instruction}"), &calls);
    }
}

fn contracts(directory: &str) {
    let cache_dir = tempfile::TempDir::new().unwrap();
    let capabilities = "iterator,staking,stargate,cosmwasm_1_1,cosmwasm_1_2,cosmwasm_1_3,cosmwasm_1_4";
    let cache: TestCache = unsafe {
        Cache::new(CacheOptions::new(
            cache_dir.path(),
            capabilities_from_csv(capabilities),
            Size::mebi(100),
            MEMORY_LIMIT,
        ))
    }
    .unwrap();

    let mut files: Vec<_> = std::fs::read_dir(directory)
        .unwrap()
        .map(|entry| entry.unwrap().path())
        .filter(|path| path.extension().is_some_and(|e| e == "wasm") && !path.is_symlink())
        .collect();
    files.sort();
    for path in files {
        let name = path.file_stem().unwrap().to_str().unwrap().to_string();
        let wasm = std::fs::read(&path).unwrap();
        let checksum = match cache.store_code(&wasm, true, true) {
            Ok(checksum) => checksum,
            Err(error) => {
                emit(
                    "contracts",
                    &format!("{name}/store"),
                    json!({"outcome": "error", "wasm_sha256": sha(&wasm), "error": error.to_string()}),
                );
                continue;
            }
        };
        let report = cache.analyze(&checksum).unwrap();
        let mut required: Vec<_> = report.required_capabilities.into_iter().collect();
        required.sort();
        emit(
            "contracts",
            &format!("{name}/store"),
            json!({
                "outcome": "ok",
                "wasm_sha256": checksum.to_hex(),
                "has_ibc_entry_points": report.has_ibc_entry_points,
                "required_capabilities": required,
            }),
        );

        let mut contract = Contract {
            cache: &cache,
            checksum,
            backend: Some(mock_backend(&[])),
        };
        // Malformed input first, on empty storage, then the scripted calls.
        for entry in ["instantiate", "execute", "query"] {
            for (label, msg) in junk_messages() {
                let (record, _) = contract.call(entry, "creator", &msg, NORMAL_GAS);
                emit("contracts", &format!("{name}/junk/{entry}/{label}"), record);
            }
        }
        for (index, (entry, sender, msg, gas)) in script(&name).into_iter().enumerate() {
            let (mut record, _) = contract.call(entry, sender, msg.as_bytes(), gas);
            record["msg"] = msg.into();
            emit("contracts", &format!("{name}/script/{index}-{entry}"), record);
        }
        if name.starts_with("floaty") {
            floaty_instructions(&mut contract, &name);
        }
    }
}

// --------------------------------------------------------------- scan

/// Counts the float operators in each Wasm file of a directory. The two
/// compilers disagree on some NaN results, so a contract with no float
/// operators cannot reach that difference.
fn scan(directory: &str) {
    use wasmer::wasmparser::{Parser, Payload};
    let mut files: Vec<_> = std::fs::read_dir(directory)
        .unwrap()
        .map(|entry| entry.unwrap().path())
        .filter(|path| path.extension().is_some_and(|e| e == "wasm"))
        .collect();
    files.sort();
    for path in files {
        let wasm = std::fs::read(&path).unwrap();
        let mut operators = 0u64;
        let mut floats = BTreeMap::<String, u64>::new();
        let mut negations = BTreeMap::<String, u64>::new();
        let mut error = None;
        for payload in Parser::new(0).parse_all(&wasm) {
            match payload {
                Ok(Payload::CodeSectionEntry(body)) => {
                    let mut previous = String::new();
                    for operator in body.get_operators_reader().unwrap() {
                        operators += 1;
                        let name = format!("{:?}", operator.unwrap());
                        let name = name.split([' ', '{']).next().unwrap();
                        if name.contains("F32") || name.contains("F64") {
                            *floats.entry(name.into()).or_default() += 1;
                        }
                        // The compilers differ on a negated arithmetic
                        // result, so say what each negation follows.
                        if name == "F32Neg" || name == "F64Neg" {
                            let pair = format!("{previous} {name}");
                            *negations.entry(pair).or_default() += 1;
                        }
                        previous = name.into();
                    }
                }
                Ok(_) => {}
                Err(e) => {
                    error = Some(e.to_string());
                    break;
                }
            }
        }
        let name = path.file_stem().unwrap().to_str().unwrap();
        emit(
            "scan",
            name,
            json!({
                "outcome": if error.is_some() { "error" } else { "ok" },
                "error": error,
                "wasm_sha256": sha(&wasm),
                "operators": operators,
                "float_operators": floats.values().sum::<u64>(),
                "float_operator_counts": floats,
                "negation_operands": negations,
            }),
        );
    }
}

fn main() {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let number = |index: usize| -> u64 { args[index].parse().unwrap() };
    match args.first().map(String::as_str) {
        Some("edge") => {
            edge_recursion();
            edge_gas_sweep();
            edge_memory();
            edge_traps();
            edge_float();
            edge_big();
            edge_fp_state();
        }
        // Several ranges run in one process, to show one module changing
        // the result of a later one.
        // `fuzz-int` generates modules without float operators.
        Some(mode @ ("fuzz" | "fuzz-int"))
            if args.len() >= 3 && args.len() % 2 == 1 =>
        {
            for pair in (1..args.len()).step_by(2) {
                fuzz(number(pair), number(pair + 1), mode == "fuzz");
            }
        }
        Some("dump") if args.len() == 3 => {
            std::fs::write(&args[2], fuzz_module(number(1), true)).unwrap()
        }
        Some("contracts") if args.len() == 2 => contracts(&args[1]),
        Some("scan") if args.len() == 2 => scan(&args[1]),
        _ => {
            eprintln!(
                "usage: cldiff edge | fuzz|fuzz-int FIRST_SEED COUNT... | dump SEED FILE | contracts DIRECTORY | scan DIRECTORY"
            );
            std::process::exit(2);
        }
    }
}
