//! A call stack limit that is counted in Wasm, so every compiler and CPU
//! stops a call chain at the same call with the same error.
//!
//! Each function gets a frame size computed from its Wasm alone:
//! [`FRAME_BASE`] plus [`SLOT`] bytes for every parameter, local, and
//! operand stack value, plus the stack arguments of the function's widest
//! call. A call adds the caller's frame at that call to a per-instance
//! counter and takes it off again when the call returns. A function traps on
//! entry if the counter plus its largest possible frame exceeds
//! [`STACK_BUDGET`].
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
    AsStoreMut, ExportIndex, GlobalInit, GlobalType, Instance,
    LocalFunctionIndex, Mutability, Type, Value,
};
use wasmer_types::{GlobalIndex, MiddlewareError, ModuleInfo};

/// Bytes of counted call stack one instance may use.
pub const STACK_BUDGET: u64 = 1024 * 1024;

/// Bytes of native stack for Wasm code. The compilers use at most twice the
/// counted size for a frame, so this leaves the same amount again spare.
pub const NATIVE_STACK_SIZE: usize = 4 * 1024 * 1024;

/// Counted bytes for a frame with no parameters, locals, or operands.
const FRAME_BASE: u64 = 64;

/// Counted bytes for one parameter, local, or operand stack value.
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

fn error(message: impl Into<String>) -> MiddlewareError {
    MiddlewareError::new("StackLimit", message)
}

/// Counted frame sizes of one function.
#[derive(Debug, PartialEq)]
struct Frames {
    /// The function's frame at its largest operand stack.
    entry: u64,
    /// The function's frame at each `call` and `call_indirect`, in order.
    calls: Vec<u64>,
}

/// Computes the frames of every function defined in the module.
fn module_frames(wasm: &[u8]) -> Result<Vec<Frames>, String> {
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
            let fixed = FRAME_BASE + SLOT * u64::from(function.len_locals());
            // Per call: the operands below the arguments, and the
            // arguments passed on the stack.
            let mut calls = Vec::new();
            let mut height = 0;
            let mut operators = body.get_operators_reader()?;
            while !operators.eof() {
                let (operator, offset) = operators.read_with_offset()?;
                let resources = function.resources();
                // The callee's type, and the operands the call takes
                // besides the arguments.
                let call = match operator {
                    Operator::Call { function_index } => resources
                        .type_id_of_function(function_index)
                        .map(|id| (resources.sub_type_at_id(id), 0)),
                    Operator::CallIndirect { type_index, .. } => {
                        resources.sub_type_at(type_index).map(|ty| (ty, 1))
                    }
                    _ => None,
                };
                if let Some((ty, table_index)) = call {
                    let arguments = ty.unwrap_func().params().len() as u64;
                    let passed = arguments.saturating_sub(REGISTER_ARGUMENTS);
                    let below = u64::from(function.operand_stack_height())
                        .saturating_sub(arguments + table_index);
                    calls.push((below, passed));
                }
                function.op(offset, &operator)?;
                height = height.max(u64::from(function.operand_stack_height()));
            }
            // A compiler may reserve room for the widest call's stack
            // arguments in the frame for as long as the function runs.
            let reserved =
                calls.iter().map(|&(_, passed)| passed).max().unwrap_or(0);
            let frame =
                |slots: u64| fixed + SLOT * (slots + reserved);
            module.push(Frames {
                entry: frame(height),
                calls: calls
                    .iter()
                    .map(|&(below, passed)| frame(below + passed))
                    .collect(),
            });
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
    frames: Mutex<Option<Arc<Vec<Frames>>>>,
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
            next_call: 0,
            entered: false,
        })
    }
}

#[derive(Debug)]
struct FunctionStackLimit {
    frames: Arc<Vec<Frames>>,
    function: usize,
    stack_used: u32,
    next_call: usize,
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
        let missing = || error("unknown function or call");
        let frames = self.frames.get(self.function).ok_or_else(missing)?;
        let global_index = self.stack_used;
        if !self.entered {
            self.entered = true;
            // if stack_used > STACK_BUDGET - entry { stack_used = EXCEEDED; trap }
            state.extend(&[
                Operator::GlobalGet { global_index },
                Operator::I64Const {
                    value: STACK_BUDGET as i64 - frames.entry as i64,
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
            let bytes = *frames.calls.get(self.next_call).ok_or_else(missing)?;
            self.next_call += 1;
            state.extend(&self.adjust(bytes, true));
            state.push_operator(operator);
            state.extend(&self.adjust(bytes, false));
        } else {
            state.push_operator(operator);
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn frames(wat: &str) -> Vec<Frames> {
        module_frames(&wat::parse_str(wat).unwrap()).unwrap()
    }

    #[test]
    fn frames_count_parameters_locals_and_operands() {
        let module = frames(
            r#"(module
              (func $leaf)
              (func $two (param i64 i32) (result i64) (local f64)
                (i64.add (local.get 0) (i64.const 1)))
              (func $caller (param i32) (result i64)
                (i64.add
                  (i64.const 5)
                  (call $two (i64.const 1) (local.get 0)))))"#,
        );
        assert_eq!(module[0], Frames { entry: 64, calls: vec![] });
        // Three locals and at most two operands.
        assert_eq!(module[1], Frames { entry: 64 + 8 * 5, calls: vec![] });
        // One local; at the call one operand lies below the two arguments,
        // and all three are the largest operand stack.
        assert_eq!(
            module[2],
            Frames { entry: 64 + 8 * 4, calls: vec![64 + 8 * 2] }
        );
    }

    #[test]
    fn frames_count_stack_arguments_twice() {
        let params = "(param i64)".repeat(10);
        let arguments = "(i64.const 0)".repeat(10);
        let module = frames(&format!(
            r#"(module (type $t (func {params})) (table 1 funcref)
              (func $many {params})
              (func $direct (call $many {arguments}))
              (func $indirect
                (call_indirect (type $t) {arguments} (i32.const 0))))"#
        ));
        assert_eq!(module[1].calls, [64 + 8 * 2 * 5]);
        assert_eq!(module[1].entry, 64 + 8 * (10 + 5));
        assert_eq!(module[2].calls, [64 + 8 * 2 * 5]);
        assert_eq!(module[2].entry, 64 + 8 * (11 + 5));
    }

    #[test]
    fn frames_count_the_widest_call_at_every_call() {
        let params = "(param i64)".repeat(10);
        let arguments = "(i64.const 0)".repeat(10);
        let module = frames(&format!(
            r#"(module
              (func $many {params})
              (func $none)
              (func $both (call $none) (call $many {arguments})))"#
        ));
        // Five stack arguments are reserved at the call that passes none.
        assert_eq!(module[2].calls, [64 + 8 * 5, 64 + 8 * 2 * 5]);
    }

    #[test]
    fn instance_is_usable_after_a_stopped_call() {
        let mut instance = crate::testing::mock_instance(&recursive(), &[]);
        for _ in 0..2 {
            instance.call_function1("rec", &[Value::I32(i32::MAX)]).unwrap_err();
            let result =
                instance.call_function1("rec", &[Value::I32(100)]).unwrap();
            assert_eq!(result, Value::I32(0));
        }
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

    #[test]
    fn stopped_call_returns_a_fixed_runtime_error() {
        let mut instance = crate::testing::mock_instance(&recursive(), &[]);
        let result = instance.call_function1("rec", &[Value::I32(i32::MAX)]);
        match result.unwrap_err() {
            crate::VmError::RuntimeErr { msg, .. } => {
                assert_eq!(msg, STACK_LIMIT_MESSAGE)
            }
            other => panic!("unexpected error: {other:?}"),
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
        let operands = 140_000;
        let oversized = "(i64.const 1)".repeat(operands)
            + &"i64.add ".repeat(operands - 1)
            + "drop";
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
}
