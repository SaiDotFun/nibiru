//! A call depth limit that is counted in Wasm, so every compiler and CPU
//! stops a call chain at the same call with the same error.
//!
//! A call adds one to a per-instance counter and takes it off again when
//! the call returns. A function traps on entry if [`MAX_CALL_DEPTH`]
//! functions are already running.
//!
//! [`check_native_frames`] holds every compiled function to
//! [`MAX_NATIVE_FRAME`] bytes of native stack, so the deepest chain fits in
//! [`NATIVE_STACK_SIZE`].
//!
//! A trap leaves the counter raised. The host resets it with
//! [`reset_stack_used`] when the outermost call into the instance ends.

use std::sync::Mutex;

use wasmer::sys::{FunctionMiddleware, MiddlewareReaderState, ModuleMiddleware};
use wasmer::wasmparser::{BlockType, Operator};
use wasmer::{
    AsStoreMut, ExportIndex, GlobalInit, GlobalType, Instance,
    LocalFunctionIndex, Module, Mutability, Type, Value,
};
use wasmer_types::{GlobalIndex, MiddlewareError, ModuleInfo};

/// The most Wasm functions one instance may have running at once.
pub const MAX_CALL_DEPTH: i64 = 1000;

/// The most native stack one compiled function may use, in bytes.
pub const MAX_NATIVE_FRAME: usize = 60 * 1024;

/// Bytes of native stack for Wasm code: room for [`MAX_CALL_DEPTH`] frames
/// of [`MAX_NATIVE_FRAME`] bytes, for one more function that checks the
/// depth only after its frame exists, and 5 MiB to spare.
pub const NATIVE_STACK_SIZE: usize = 64 * 1024 * 1024;

/// Native bytes a frame uses besides what the compiler reports: the return
/// address, the registers the function entry saves (32 bytes at most), and
/// padding to the stack alignment (16 bytes at most).
const NATIVE_FRAME_OVERHEAD: usize = 48;

/// Name of the exported global that counts the calls in progress.
const STACK_USED: &str = "cosmwasm_vm_stack_used";

/// Value of the counter after the limit stopped a call.
const EXCEEDED: i64 = i64::MAX;

/// Error text for a call chain stopped by the limit.
pub const STACK_LIMIT_MESSAGE: &str = "Wasm call stack limit exceeded";

/// Returns true if the stack limit stopped a call in this instance.
pub fn stack_limit_exceeded(
    store: &mut impl AsStoreMut,
    instance: &Instance,
) -> bool {
    instance
        .exports
        .get_global(STACK_USED)
        .is_ok_and(|used| used.get(store) == Value::I64(EXCEEDED))
}

/// Clears the counter, which a trap leaves raised.
pub fn reset_stack_used(store: &mut impl AsStoreMut, instance: &Instance) {
    if let Ok(used) = instance.exports.get_global(STACK_USED) {
        used.set(store, Value::I64(0))
            .expect("the stack counter is a mutable i64 global");
    }
}

/// Checks that no function of a compiled module uses more native stack than
/// [`MAX_NATIVE_FRAME`].
pub fn check_native_frames(module: &Module) -> Result<(), String> {
    let artifact = module.sys_artifact().ok_or("the module has no artifact")?;
    if !artifact.allocated() {
        // Compiled for another kind of machine. It cannot run here.
        return Ok(());
    }
    let frames = artifact
        .finished_functions_max_stack_usage()
        .ok_or("the module has no compiled functions to check")?;
    for (function, frame) in frames {
        let frame = frame.ok_or("the compiler reported no frame size")?
            + NATIVE_FRAME_OVERHEAD;
        if frame > MAX_NATIVE_FRAME {
            return Err(format!(
                "Function {}: native stack frame of {frame} bytes exceeds {MAX_NATIVE_FRAME} bytes",
                function.as_u32()
            ));
        }
    }
    Ok(())
}

/// The module-level middleware. Use one per module, after metering, so the
/// operators it adds cost no gas.
#[derive(Debug, Default)]
pub struct StackLimit {
    stack_used: Mutex<Option<GlobalIndex>>,
}

impl ModuleMiddleware for StackLimit {
    fn transform_module_info(
        &self,
        module_info: &mut ModuleInfo,
    ) -> Result<(), MiddlewareError> {
        let index = module_info
            .globals
            .push(GlobalType::new(Type::I64, Mutability::Var));
        module_info
            .global_initializers
            .push(GlobalInit::I64Const(0));
        module_info
            .exports
            .insert(STACK_USED.to_string(), ExportIndex::Global(index));
        *self.stack_used.lock().unwrap() = Some(index);
        Ok(())
    }

    fn generate_function_middleware<'a>(
        &self,
        _index: LocalFunctionIndex,
    ) -> Box<dyn FunctionMiddleware<'a> + 'a> {
        let stack_used = *self.stack_used.lock().unwrap();
        Box::new(FunctionStackLimit {
            stack_used: stack_used
                .expect("transform_module_info runs first")
                .as_u32(),
            entered: false,
        })
    }
}

#[derive(Debug)]
struct FunctionStackLimit {
    stack_used: u32,
    entered: bool,
}

impl FunctionStackLimit {
    /// Operators that add one to the counter or take one off.
    fn adjust<'a>(&self, add: bool) -> [Operator<'a>; 4] {
        let global_index = self.stack_used;
        [
            Operator::GlobalGet { global_index },
            Operator::I64Const { value: 1 },
            if add {
                Operator::I64Add
            } else {
                Operator::I64Sub
            },
            Operator::GlobalSet { global_index },
        ]
    }
}

impl<'a> FunctionMiddleware<'a> for FunctionStackLimit {
    fn feed(
        &mut self,
        operator: Operator<'a>,
        state: &mut MiddlewareReaderState<'a>,
    ) -> Result<(), MiddlewareError> {
        let global_index = self.stack_used;
        if !self.entered {
            self.entered = true;
            // The counter holds the callers in progress.
            // if stack_used >= MAX_CALL_DEPTH { stack_used = EXCEEDED; trap }
            state.extend(&[
                Operator::GlobalGet { global_index },
                Operator::I64Const {
                    value: MAX_CALL_DEPTH,
                },
                Operator::I64GeS,
                Operator::If {
                    blockty: BlockType::Empty,
                },
                Operator::I64Const { value: EXCEEDED },
                Operator::GlobalSet { global_index },
                Operator::Unreachable,
                Operator::End,
            ]);
        }
        if matches!(
            operator,
            Operator::Call { .. } | Operator::CallIndirect { .. }
        ) {
            state.extend(&self.adjust(true));
            state.push_operator(operator);
            state.extend(&self.adjust(false));
        } else {
            state.push_operator(operator);
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::{
        mock_instance_with_gas_limit, MockApi, MockQuerier, MockStorage,
    };

    /// A contract with the given functions besides the required exports.
    fn contract(functions: &str) -> Vec<u8> {
        wat::parse_str(format!(
            r#"(module
                (memory 1)
                (export "memory" (memory 0))
                (type (func))
                (func (type 0) nop)
                (export "interface_version_8" (func 0))
                (export "instantiate" (func 0))
                (export "allocate" (func 0))
                (export "deallocate" (func 0))
                {functions})"#
        ))
        .unwrap()
    }

    /// A contract whose export `rec` calls itself as often as its argument.
    fn recursive() -> Vec<u8> {
        contract(
            r#"(func $rec (export "rec") (param i32) (result i32)
                (if (result i32) (local.get 0)
                  (then (call $rec (i32.sub (local.get 0) (i32.const 1))))
                  (else (i32.const 0))))"#,
        )
    }

    /// An instance of [`recursive`] with gas for several calls that reach
    /// the limit.
    fn recursive_instance() -> crate::Instance<MockApi, MockStorage, MockQuerier>
    {
        mock_instance_with_gas_limit(&recursive(), u64::MAX / 2)
    }

    #[test]
    fn stopped_call_returns_a_fixed_runtime_error() {
        let mut instance = recursive_instance();
        let result = instance.call_function1("rec", &[Value::I32(i32::MAX)]);
        match result.unwrap_err() {
            crate::VmError::RuntimeErr { msg, .. } => {
                assert_eq!(msg, STACK_LIMIT_MESSAGE)
            }
            other => panic!("unexpected error: {other:?}"),
        }
    }

    #[test]
    fn instance_is_usable_after_a_stopped_call() {
        let mut instance = recursive_instance();
        for _ in 0..2 {
            instance
                .call_function1("rec", &[Value::I32(i32::MAX)])
                .unwrap_err();
            let result =
                instance.call_function1("rec", &[Value::I32(100)]).unwrap();
            assert_eq!(result, Value::I32(0));
        }
    }

    #[test]
    fn calls_stop_at_the_depth_limit() {
        let mut instance = recursive_instance();
        // `rec(n)` runs n + 1 functions at once.
        let deepest = Value::I32(MAX_CALL_DEPTH as i32 - 1);
        assert_eq!(
            instance.call_function1("rec", &[deepest]).unwrap(),
            Value::I32(0)
        );
        let too_deep = Value::I32(MAX_CALL_DEPTH as i32);
        instance.call_function1("rec", &[too_deep]).unwrap_err();
    }
}
