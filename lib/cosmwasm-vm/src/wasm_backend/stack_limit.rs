//! A call stack limit that is counted in Wasm, so every compiler and CPU
//! stops a call chain at the same call with the same error.
//!
//! Each function gets one frame size computed from its Wasm alone:
//! [`FRAME_BASE`] plus [`SLOT`] bytes for every parameter and local, for
//! every operator in its body, and for every stack argument of its widest
//! call. A call adds the caller's frame to a per-instance
//! counter and takes it off again when the call returns. A function traps on
//! entry if the counter plus its own frame exceeds [`STACK_BUDGET`].
//!
//! The native stack is [`NATIVE_STACK_SIZE`], larger than the budget, so the
//! count is exhausted before the native stack is.
//!
//! A trap leaves the counter raised. The host resets it with
//! [`reset_stack_used`] when the outermost call into the instance ends.

use std::sync::{Arc, Mutex};

use wasmer::sys::{FunctionMiddleware, MiddlewareReaderState, ModuleMiddleware};
use wasmer::wasmparser::{
    BlockType, FuncValidatorAllocations, Operator, Parser, ValidPayload,
    Validator, WasmFeatures, WasmModuleResources,
};
use wasmer::{
    AsStoreMut, ExportIndex, GlobalInit, GlobalType, Instance, Module,
    LocalFunctionIndex, Mutability, Type, Value,
};
use wasmer_types::{GlobalIndex, MiddlewareError, ModuleInfo};

/// Bytes of counted call stack one instance may use.
pub const STACK_BUDGET: u64 = 16 * 1024 * 1024;

/// Bytes of native stack for Wasm code. [`check_native_frames`] holds every
/// compiled frame to [`NATIVE_FRAME_RATIO`] times its counted size and to
/// [`MAX_NATIVE_FRAME`]. A call chain within the budget plus the frame of
/// one more function, which checks the budget only after its frame exists,
/// then uses at most 56 MiB.
pub const NATIVE_STACK_SIZE: usize = 64 * 1024 * 1024;

/// The most native stack a compiled frame may use for each counted byte.
const NATIVE_FRAME_RATIO: u64 = 3;

/// The most native stack any one compiled frame may use.
const MAX_NATIVE_FRAME: u64 = 8 * 1024 * 1024;

/// Native bytes a frame uses besides what the compiler reports: the return
/// address, the registers the function entry saves (32 bytes at most), and
/// padding to the stack alignment (16 bytes at most).
const NATIVE_FRAME_OVERHEAD: u64 = 48;

/// Counted bytes for a frame with no parameters, locals, or operators.
const FRAME_BASE: u64 = 64;

/// Counted bytes for one parameter, local, or operator.
const SLOT: u64 = 8;

/// A call's arguments beyond this many are passed on the stack. They are
/// counted where they are computed and again where they are passed.
const REGISTER_ARGUMENTS: u64 = 5;

/// Name of the exported global that holds the counted bytes in use.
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

/// The native and the counted frame size of every function in a compiled
/// module that can run on this machine.
fn frame_sizes(module: &Module, wasm: &[u8]) -> Result<Vec<(u64, u64)>, String> {
    let artifact = module.sys_artifact().ok_or("the module has no artifact")?;
    if !artifact.allocated() {
        // Compiled for another kind of machine. It cannot run here.
        return Ok(Vec::new());
    }
    let native = artifact
        .finished_functions_max_stack_usage()
        .ok_or("the module has no compiled functions to check")?;
    let counted = module_frames(wasm)?;
    if native.len() != counted.len() {
        return Err("the compiler reported another number of functions".into());
    }
    native
        .into_iter()
        .zip(counted)
        .map(|((_, native), counted)| {
            let native = native.ok_or("the compiler reported no frame size")?;
            Ok((native as u64 + NATIVE_FRAME_OVERHEAD, counted))
        })
        .collect()
}

/// Checks that no compiled function uses more native stack than its counted
/// frame allows. With this, a call chain reaches [`STACK_BUDGET`] before it
/// can reach the end of the native stack.
pub fn check_native_frames(module: &Module, wasm: &[u8]) -> Result<(), String> {
    for (function, (native, counted)) in
        frame_sizes(module, wasm)?.into_iter().enumerate()
    {
        check_native_frame(native, counted)
            .map_err(|e| format!("Function {function}: {e}"))?;
    }
    Ok(())
}

fn check_native_frame(native: u64, counted: u64) -> Result<(), String> {
    if native > MAX_NATIVE_FRAME || native > NATIVE_FRAME_RATIO * counted {
        return Err(format!(
            "native stack frame of {native} bytes is too large for a counted frame of {counted} bytes"
        ));
    }
    Ok(())
}

fn error(message: impl Into<String>) -> MiddlewareError {
    MiddlewareError::new("StackLimit", message)
}

/// Computes the counted frame size of every function defined in the module.
fn module_frames(wasm: &[u8]) -> Result<Vec<u64>, String> {
    let mut validator = Validator::new_with_features(WasmFeatures::all());
    let mut allocations = FuncValidatorAllocations::default();
    let mut module = Vec::new();
    for payload in Parser::new(0).parse_all(wasm) {
        let payload = payload.map_err(|e| e.to_string())?;
        let valid = validator.payload(&payload).map_err(|e| e.to_string())?;
        let ValidPayload::Func(function, body) = valid else {
            continue;
        };
        let mut function = function.into_validator(allocations);
        (|| {
            let mut locals = body.get_locals_reader()?;
            for _ in 0..locals.get_count() {
                let offset = locals.original_position();
                let (count, ty) = locals.read()?;
                function.define_locals(offset, count, ty)?;
            }
            // A compiler may keep a place in the frame for every value the
            // function computes anywhere, and for the stack arguments of
            // its widest call, for as long as the function runs. A call
            // computes its results, any other operator at most one value.
            let (mut values, mut passed) = (0, 0);
            let mut operators = body.get_operators_reader()?;
            while !operators.eof() {
                let (operator, offset) = operators.read_with_offset()?;
                let resources = function.resources();
                let callee = match operator {
                    Operator::Call { function_index } => resources
                        .type_id_of_function(function_index)
                        .map(|id| resources.sub_type_at_id(id)),
                    Operator::CallIndirect { type_index, .. } => {
                        resources.sub_type_at(type_index)
                    }
                    _ => None,
                };
                values += 1;
                if let Some(ty) = callee {
                    let ty = ty.unwrap_func();
                    let arguments = ty.params().len() as u64;
                    passed = passed
                        .max(arguments.saturating_sub(REGISTER_ARGUMENTS));
                    values += (ty.results().len() as u64).saturating_sub(1);
                }
                function.op(offset, &operator)?;
            }
            let slots = u64::from(function.len_locals()) + values + passed;
            module.push(FRAME_BASE + SLOT * slots);
            wasmer::wasmparser::Result::Ok(())
        })()
        .map_err(|e: wasmer::wasmparser::BinaryReaderError| e.to_string())?;
        allocations = function.into_allocations();
    }
    Ok(module)
}

/// The module-level middleware. Use one per module, after metering, so the
/// operators it adds cost no gas.
#[derive(Debug, Default)]
pub struct StackLimit {
    frames: Mutex<Option<Arc<Vec<u64>>>>,
    stack_used: Mutex<Option<GlobalIndex>>,
}

impl ModuleMiddleware for StackLimit {
    fn inspect_module(&self, wasm: &[u8]) -> Result<(), MiddlewareError> {
        let frames = module_frames(wasm).map_err(error)?;
        *self.frames.lock().unwrap() = Some(Arc::new(frames));
        Ok(())
    }

    fn transform_module_info(
        &self,
        module_info: &mut ModuleInfo,
    ) -> Result<(), MiddlewareError> {
        let index = module_info
            .globals
            .push(GlobalType::new(Type::I64, Mutability::Var));
        module_info.global_initializers.push(GlobalInit::I64Const(0));
        module_info
            .exports
            .insert(STACK_USED.to_string(), ExportIndex::Global(index));
        *self.stack_used.lock().unwrap() = Some(index);
        Ok(())
    }

    fn generate_function_middleware<'a>(
        &self,
        index: LocalFunctionIndex,
    ) -> Box<dyn FunctionMiddleware<'a> + 'a> {
        let frames = self.frames.lock().unwrap().clone();
        let stack_used = *self.stack_used.lock().unwrap();
        Box::new(FunctionStackLimit {
            frames: frames.expect("inspect_module runs first"),
            function: index.as_u32() as usize,
            stack_used: stack_used.expect("transform_module_info runs first").as_u32(),
            entered: false,
        })
    }
}

#[derive(Debug)]
struct FunctionStackLimit {
    frames: Arc<Vec<u64>>,
    function: usize,
    stack_used: u32,
    entered: bool,
}

impl FunctionStackLimit {
    /// Operators that change the counter by `bytes`.
    fn adjust<'a>(&self, bytes: u64, add: bool) -> [Operator<'a>; 4] {
        let global_index = self.stack_used;
        [
            Operator::GlobalGet { global_index },
            Operator::I64Const { value: bytes as i64 },
            if add { Operator::I64Add } else { Operator::I64Sub },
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
        let frame = *self
            .frames
            .get(self.function)
            .ok_or_else(|| error("unknown function"))?;
        let global_index = self.stack_used;
        if !self.entered {
            self.entered = true;
            // if stack_used > STACK_BUDGET - frame { stack_used = EXCEEDED; trap }
            state.extend(&[
                Operator::GlobalGet { global_index },
                Operator::I64Const {
                    value: STACK_BUDGET as i64 - frame as i64,
                },
                Operator::I64GtS,
                Operator::If { blockty: BlockType::Empty },
                Operator::I64Const { value: EXCEEDED },
                Operator::GlobalSet { global_index },
                Operator::Unreachable,
                Operator::End,
            ]);
        }
        if matches!(operator, Operator::Call { .. } | Operator::CallIndirect { .. }) {
            state.extend(&self.adjust(frame, true));
            state.push_operator(operator);
            state.extend(&self.adjust(frame, false));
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

    fn frames(wat: &str) -> Vec<u64> {
        module_frames(&wat::parse_str(wat).unwrap()).unwrap()
    }

    #[test]
    fn frames_count_parameters_locals_and_operators() {
        let module = frames(
            r#"(module
              (func $leaf)
              (func $two (param i64 i32) (result i64) (local f64)
                (i64.add (local.get 0) (i64.const 1)))
              (func $pair (result i64 i64) (i64.const 1) (i64.const 2))
              (func $sum (result i64) (i64.add (call $pair))))"#,
        );
        // Every body ends with one more operator, `end`. The call in `$sum`
        // counts once for each of its two results.
        assert_eq!(
            module,
            [64 + 8, 64 + 8 * (3 + 4), 64 + 8 * 3, 64 + 8 * 4]
        );
    }

    #[test]
    fn frames_count_stack_arguments_of_the_widest_call() {
        let params = "(param i64)".repeat(10);
        let arguments = "(i64.const 0)".repeat(10);
        let module = frames(&format!(
            r#"(module (type $t (func {params})) (table 1 funcref)
              (func $many {params})
              (func $leaf)
              (func $direct (call $leaf) (call $many {arguments}))
              (func $indirect
                (call_indirect (type $t) {arguments} (i32.const 0))))"#
        ));
        // Ten parameters; thirteen operators and five stack arguments in
        // each caller.
        assert_eq!(
            module,
            [64 + 8 * 11, 64 + 8, 64 + 8 * (13 + 5), 64 + 8 * (13 + 5)]
        );
    }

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
    fn recursive_instance(
    ) -> crate::Instance<MockApi, MockStorage, MockQuerier> {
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
            instance.call_function1("rec", &[Value::I32(i32::MAX)]).unwrap_err();
            let result =
                instance.call_function1("rec", &[Value::I32(100)]).unwrap();
            assert_eq!(result, Value::I32(0));
        }
    }

    #[test]
    fn start_function_over_the_limit_fails_like_any_start_function() {
        // A start function runs with no gas, so instantiation fails for
        // every start function. One whose frame is over the budget fails
        // the same way. The text after this prefix names the code offset.
        let instantiate = |start: &str| {
            let wasm = contract(&format!("(func $start {start}) (start $start)"));
            let (options, memory_limit) =
                crate::testing::mock_instance_options();
            let result = crate::Instance::from_code(
                &wasm,
                crate::testing::mock_backend(&[]),
                options,
                memory_limit,
            );
            match result.map(|_| ()).unwrap_err() {
                crate::VmError::InstantiationErr { msg, .. } => msg,
                other => panic!("unexpected error: {other:?}"),
            }
        };
        let oversized = "nop ".repeat(2_100_000);
        for start in ["", "nop", &oversized] {
            let error = instantiate(start);
            assert!(
                error.starts_with(
                    "Error instantiating module: RuntimeError: unreachable"
                ),
                "{error}"
            );
        }
    }

    #[test]
    fn native_frames_are_held_to_their_counted_size() {
        check_native_frame(3 * 72, 72).unwrap();
        check_native_frame(3 * 72 + 1, 72).unwrap_err();
        check_native_frame(MAX_NATIVE_FRAME, STACK_BUDGET).unwrap();
        check_native_frame(MAX_NATIVE_FRAME + 1, STACK_BUDGET).unwrap_err();

        // A compiled module reports a frame for every function.
        let wasm = recursive();
        let engine = crate::wasm_backend::make_compiling_engine(None);
        let module = crate::wasm_backend::compile(&engine, &wasm).unwrap();
        let sizes = frame_sizes(&module, &wasm).unwrap();
        assert_eq!(sizes.len(), 2);
        for (native, counted) in sizes {
            assert!(native >= NATIVE_FRAME_OVERHEAD && native <= 3 * counted);
        }
    }
}
