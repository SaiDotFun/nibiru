use cosmwasm_vm::{BackendResult, GasInfo, Querier};
use nibiru_std::cw::{Binary, ContractResult, SystemError, SystemResult};

use crate::error::GoError;
use crate::memory::{U8SliceView, UnmanagedVector};

// this represents something passed in from the caller side of FFI
#[repr(C)]
#[derive(Clone)]
pub struct querier_t {
    _private: [u8; 0],
}

#[repr(C)]
#[derive(Clone)]
pub struct Querier_vtable {
    // We return errors through the return buffer, but may return non-zero error codes on panic
    pub query_external: extern "C" fn(
        *const querier_t,
        u64,
        *mut u64,
        U8SliceView,
        *mut UnmanagedVector, // result output
        *mut UnmanagedVector, // error message output
    ) -> i32,
    pub module_kv_read: extern "C" fn(
        *const querier_t,
        u64,
        *mut u64,
        U8SliceView,
        *mut UnmanagedVector, // result output
        *mut UnmanagedVector, // error message output
    ) -> i32,
}

#[repr(C)]
#[derive(Clone)]
pub struct GoQuerier {
    pub state: *const querier_t,
    pub vtable: Querier_vtable,
}

// TODO: check if we can do this safer...
unsafe impl Send for GoQuerier {}

impl Querier for GoQuerier {
    fn module_kv_read(
        &self,
        request: &[u8],
        gas_limit: u64,
    ) -> BackendResult<Vec<u8>> {
        let mut output = UnmanagedVector::default();
        let mut error = UnmanagedVector::default();
        let mut used = 0;
        let status: GoError = (self.vtable.module_kv_read)(
            self.state,
            gas_limit,
            &mut used,
            U8SliceView::new(Some(request)),
            &mut output,
            &mut error,
        )
        .into();
        let bytes = output.consume();
        let result = unsafe {
            status.into_result(error, || "module KV read failed".into())
        }
        .map(|_| bytes.unwrap_or_default());
        (result, GasInfo::with_externally_used(used))
    }

    fn query_raw(
        &self,
        request: &[u8],
        gas_limit: u64,
    ) -> BackendResult<SystemResult<ContractResult<Binary>>> {
        let mut output = UnmanagedVector::default();
        let mut error_msg = UnmanagedVector::default();
        let mut used_gas = 0_u64;
        let go_result: GoError = (self.vtable.query_external)(
            self.state,
            gas_limit,
            &mut used_gas as *mut u64,
            U8SliceView::new(Some(request)),
            &mut output as *mut UnmanagedVector,
            &mut error_msg as *mut UnmanagedVector,
        )
        .into();
        // We destruct the UnmanagedVector here, no matter if we need the data.
        let output = output.consume();

        let gas_info = GasInfo::with_externally_used(used_gas);

        // return complete error message (reading from buffer for GoError::Other)
        let default = || {
            format!(
                "Failed to query another contract with this request: {}",
                String::from_utf8_lossy(request)
            )
        };
        unsafe {
            if let Err(err) = go_result.into_result(error_msg, default) {
                return (Err(err), gas_info);
            }
        }

        let bin_result: Vec<u8> = output.unwrap_or_default();
        let result = serde_json::from_slice(&bin_result).or_else(|e| {
            Ok(SystemResult::Err(SystemError::InvalidResponse {
                error: format!("Parsing Go response: {e}"),
                response: bin_result.into(),
            }))
        });
        (result, gas_info)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use cosmwasm_vm::BackendError;

    extern "C" fn read(
        _: *const querier_t,
        limit: u64,
        used: *mut u64,
        _: U8SliceView,
        result: *mut UnmanagedVector,
        error: *mut UnmanagedVector,
    ) -> i32 {
        // The test querier always supplies live, distinct output pointers.
        unsafe {
            *used = 42;
            match limit {
                0..=41 => GoError::OutOfGas as i32,
                42 => {
                    *error = UnmanagedVector::some(b"invalid key".to_vec());
                    GoError::User as i32
                }
                _ => {
                    *result = UnmanagedVector::some(vec![0, 255, 128]);
                    GoError::None as i32
                }
            }
        }
    }

    #[test]
    fn module_kv_read_preserves_binary_results_errors_and_gas() {
        let querier = GoQuerier {
            state: std::ptr::null(),
            vtable: Querier_vtable {
                query_external: read,
                module_kv_read: read,
            },
        };
        for (limit, expected) in [
            (41, Err(BackendError::out_of_gas())),
            (42, Err(BackendError::user_err("invalid key"))),
            (43, Ok(vec![0, 255, 128])),
        ] {
            let (result, gas) = querier.module_kv_read(&[1], limit);
            assert_eq!(result, expected);
            assert_eq!(gas.externally_used, 42);
        }
    }
}
