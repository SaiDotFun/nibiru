use super::{ExtRawRequest, Module};
use crate::cw::{Querier, StdError, StdResult};

const VERSION: u8 = 1;
const KEYS: usize = 2048;
const REQUEST: usize = 64 * 1024;
const RESPONSE: usize = 1024 * 1024;

fn invalid() -> StdError {
    StdError::generic_err("invalid module KV frame")
}

fn take<'a>(buf: &mut &'a [u8], len: usize) -> StdResult<&'a [u8]> {
    let (part, rest) = buf.split_at_checked(len).ok_or_else(invalid)?;
    *buf = rest;
    Ok(part)
}

fn count(buf: &mut &[u8]) -> StdResult<usize> {
    let bytes = take(buf, 2)?;
    Ok(u16::from_be_bytes([bytes[0], bytes[1]]) as usize)
}

fn encode<R: ExtRawRequest>(
    request: &R,
    start: usize,
    buf: &mut Vec<u8>,
) -> StdResult<usize> {
    buf.clear();
    buf.push(VERSION);
    let mut module = None;
    let mut header = 0;
    let mut n = 0u16;
    let mut encoded = 0;
    for i in start..request.count().min(start + KEYS) {
        let (next, key) = request.key(i)?;
        let new_group = module != Some(next);
        if key.is_empty() || key.len() > REQUEST - 6 {
            return Err(StdError::generic_err("invalid module key length"));
        }
        if buf.len() + 2 + key.len() + if new_group { 3 } else { 0 } > REQUEST {
            break;
        }
        if new_group {
            module = Some(next);
            header = buf.len();
            buf.extend_from_slice(&[next as u8, 0, 0]);
            n = 0;
        }
        n += 1;
        buf[header + 1..header + 3].copy_from_slice(&n.to_be_bytes());
        buf.extend_from_slice(&(key.len() as u16).to_be_bytes());
        buf.extend_from_slice(&key);
        encoded += 1;
    }
    Ok(encoded)
}

// Reuse the encoded suffix when the host reaches its response cap.
// Rewrite the next header in consumed space so large values never force
// repeated Bech32 conversions or copies of the remaining keys.
fn resume(mut request: &mut [u8], mut done: usize) -> &mut [u8] {
    while done > 0 {
        let module = request[1];
        let n = u16::from_be_bytes([request[2], request[3]]) as usize;
        let mut pos = 4;
        for _ in 0..n.min(done) {
            pos += 2 + u16::from_be_bytes([request[pos], request[pos + 1]])
                as usize;
        }
        if done < n {
            let suffix = &mut request[pos - 4..];
            suffix[0] = VERSION;
            suffix[1] = module;
            suffix[2..4].copy_from_slice(&((n - done) as u16).to_be_bytes());
            return suffix;
        }
        done -= n;
        request = &mut request[pos - 1..];
        request[0] = VERSION;
    }
    request
}

pub(super) fn read<R: ExtRawRequest>(
    host: &dyn Querier,
    request: &R,
) -> StdResult<R::Output> {
    let mut out = R::Output::default();
    let mut start = 0;
    let mut buf = Vec::new();
    while start < request.count() {
        let mut pending = encode(request, start, &mut buf)?;
        let mut chunk = buf.as_mut_slice();
        loop {
            let response = host.module_kv_read(chunk)?;
            let mut data = response.as_slice();
            if data.len() > RESPONSE || take(&mut data, 1)? != [VERSION] {
                return Err(invalid());
            }
            let more = take(&mut data, 1)?[0];
            let done = count(&mut data)?;
            if done == 0 || done > pending || more != u8::from(done < pending) {
                return Err(invalid());
            }
            for index in start..start + done {
                let entry = take(&mut data, 5)?;
                let len =
                    u32::from_be_bytes(entry[1..].try_into().unwrap()) as usize;
                let value = match (entry[0], len) {
                    (0, _) => Some(take(&mut data, len)?),
                    (1, 0) => None,
                    _ => return Err(invalid()),
                };
                request.push(index, value, &mut out);
            }
            if !data.is_empty() {
                return Err(invalid());
            }
            start += done;
            pending -= done;
            if pending == 0 {
                break;
            }
            chunk = resume(chunk, done);
        }
    }
    Ok(out)
}

#[cfg(not(target_arch = "wasm32"))]
pub(crate) type Handler =
    dyn Fn(Module, &[u8]) -> StdResult<Option<crate::cw::Binary>>;

#[cfg(not(target_arch = "wasm32"))]
pub(crate) fn mock_read(
    mut input: &[u8],
    handler: &Handler,
) -> StdResult<Vec<u8>> {
    if input.len() > REQUEST
        || take(&mut input, 1)? != [VERSION]
        || input.is_empty()
    {
        return Err(invalid());
    }
    let mut response = vec![VERSION, 0, 0, 0];
    let mut done = 0u16;
    while !input.is_empty() {
        let module = match take(&mut input, 1)?[0] {
            1 => Module::Bank,
            2 => Module::Staking,
            3 => Module::Slashing,
            _ => return Err(invalid()),
        };
        let n = count(&mut input)?;
        if n == 0 || n + done as usize > KEYS {
            return Err(invalid());
        }
        for _ in 0..n {
            let len = count(&mut input)?;
            if len == 0 {
                return Err(invalid());
            }
            let value = handler(module, take(&mut input, len)?)?;
            let bytes = value.as_deref().unwrap_or_default();
            if bytes.len() > RESPONSE - 9 {
                return Err(invalid());
            }
            if response.len() + 5 + bytes.len() > RESPONSE {
                response[1] = 1;
                return Ok(response);
            }
            response.push(value.is_none() as u8);
            response.extend_from_slice(&(bytes.len() as u32).to_be_bytes());
            response.extend_from_slice(bytes);
            done += 1;
            response[2..4].copy_from_slice(&done.to_be_bytes());
        }
    }
    Ok(response)
}
