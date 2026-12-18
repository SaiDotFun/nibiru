//! A trap must leave the thread's floating-point control register as it
//! found it, so later calls on the thread compute with the same settings.

use cosmwasm_vm::internals::{compile, make_compiling_engine};
use wasmer::{imports, Instance, Store, Value};

/// This thread's floating-point control register: FPCR on aarch64, MXCSR
/// without its status flags on x86_64.
fn float_control() -> u64 {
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
        u64::from(value & !0x3f)
    }
}

/// `store` writes a float result at the address it is given. `start` does
/// the same past the end of memory when the module is instantiated.
fn module(ty: &str, start: bool) -> String {
    let start = if start {
        format!(
            r#"(func $start
              ({ty}.store (i32.const 65536) ({ty}.div ({ty}.const 1) ({ty}.const 3))))
            (start $start)"#
        )
    } else {
        String::new()
    };
    format!(
        r#"(module (memory 1)
          (func $store (export "store") (param i32 {ty} {ty})
            ({ty}.store (local.get 0) ({ty}.div (local.get 1) (local.get 2))))
          {start})"#
    )
}

#[test]
fn trap_in_a_float_store_leaves_float_control_state_unchanged() {
    for ty in ["f64", "f32"] {
        let engine = make_compiling_engine(None);
        let wasm = wat::parse_str(module(ty, false)).unwrap();
        let compiled = compile(&engine, &wasm).unwrap();
        let mut store = Store::new(engine);
        let instance =
            Instance::new(&mut store, &compiled, &imports! {}).unwrap();
        instance
            .exports
            .get_global("wasmer_metering_remaining_points")
            .unwrap()
            .set(&mut store, Value::I64(i64::MAX))
            .unwrap();
        let function = instance.exports.get_function("store").unwrap();
        let (one, three) = match ty {
            "f64" => (Value::F64(1.0), Value::F64(3.0)),
            _ => (Value::F32(1.0), Value::F32(3.0)),
        };
        for address in [0, 65536, -1] {
            let before = float_control();
            let result = function.call(
                &mut store,
                &[Value::I32(address), one.clone(), three.clone()],
            );
            assert_eq!(result.is_ok(), address == 0, "{ty} at {address}");
            assert_eq!(float_control(), before, "{ty} at {address}");
        }
    }
}

#[test]
fn trap_in_a_start_function_leaves_float_control_state_unchanged() {
    for ty in ["f64", "f32"] {
        let engine = make_compiling_engine(None);
        let wasm = wat::parse_str(module(ty, true)).unwrap();
        let compiled = compile(&engine, &wasm).unwrap();
        let mut store = Store::new(engine);
        let before = float_control();
        assert!(Instance::new(&mut store, &compiled, &imports! {}).is_err());
        assert_eq!(float_control(), before, "{ty}");
    }
}
