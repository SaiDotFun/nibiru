use std::{slice, time::Instant};

use cosmwasm_std::Order;
use cosmwasm_vm::Storage;

use crate::{Db, GoStorage};

#[repr(C)]
#[derive(Clone, Copy)]
pub struct E2Bytes {
    offset: usize,
    len: i64,
}

impl E2Bytes {
    fn get(self, data: &[u8]) -> Option<&[u8]> {
        (self.len >= 0)
            .then(|| &data[self.offset..self.offset + self.len as usize])
    }
}

#[repr(C)]
pub struct E2Op {
    kind: i32,
    order: i32,
    iterator: u64,
    a: E2Bytes,
    b: E2Bytes,
    key: E2Bytes,
    value: E2Bytes,
}

#[repr(C)]
pub struct E2Timing {
    wall_ns: u64,
    gas_used: u64,
    ops_ns: [u64; 5],
}

// The FFI caller owns all input and output buffers for this invocation.
// Between spans, the Go continuation publishes caches and enters nested calls.
#[no_mangle]
pub unsafe extern "C" fn e2_replay_store(
    db: Db,
    ops: *const E2Op,
    count: usize,
    ends: *const usize,
    spans: usize,
    data: *const u8,
    data_len: usize,
    verify: bool,
    per_op: bool,
    mut gas_left: u64,
    token: usize,
    resume: extern "C" fn(usize) -> bool,
    timing: *mut E2Timing,
) -> usize {
    let ops = unsafe { slice::from_raw_parts(ops, count) };
    let ends = unsafe { slice::from_raw_parts(ends, spans) };
    let data = unsafe { slice::from_raw_parts(data, data_len) };
    let timing = unsafe { &mut *timing };
    let mut store = GoStorage::new(db);
    let mut begin = 0;
    for (span, &end) in ends.iter().enumerate() {
        let start = Instant::now();
        for (i, op) in ops[begin..end].iter().enumerate() {
            let op_start = per_op.then(Instant::now);
            let a = op.a.get(data);
            let b = op.b.get(data);
            let (valid, gas) = match op.kind {
                0 => {
                    let (result, gas) = store.get(a.unwrap());
                    (
                        result.is_ok_and(|v| {
                            !verify || v.as_deref() == op.value.get(data)
                        }),
                        gas,
                    )
                }
                1 => {
                    let (result, gas) = store.set(a.unwrap(), b.unwrap());
                    (result.is_ok(), gas)
                }
                2 => {
                    let (result, gas) = store.remove(a.unwrap());
                    (result.is_ok(), gas)
                }
                3 => {
                    let (result, gas) =
                        store.scan(a, b, Order::try_from(op.order).unwrap());
                    (
                        result.is_ok_and(|id| u64::from(id) + 1 == op.iterator),
                        gas,
                    )
                }
                4 => {
                    let (result, gas) =
                        store.next((op.iterator - 1).try_into().unwrap());
                    let valid = result.is_ok_and(|record| {
                        !verify
                            || match record {
                                Some((k, v)) => {
                                    Some(k.as_slice()) == op.key.get(data)
                                        && Some(v.as_slice())
                                            == op.value.get(data)
                                }
                                None => op.key.len < 0 && op.value.len < 0,
                            }
                    });
                    (valid, gas)
                }
                _ => return begin + i,
            };
            timing.gas_used =
                timing.gas_used.saturating_add(gas.externally_used);
            let spent = gas.externally_used.saturating_add(gas.cost);
            if !valid || spent > gas_left {
                return begin + i;
            }
            gas_left -= spent;
            if let Some(start) = op_start {
                timing.ops_ns[op.kind as usize] +=
                    start.elapsed().as_nanos() as u64;
            }
        }
        timing.wall_ns += start.elapsed().as_nanos() as u64;
        begin = end;
        if span + 1 < spans && !resume(token) {
            return count + 1;
        }
    }
    count
}
