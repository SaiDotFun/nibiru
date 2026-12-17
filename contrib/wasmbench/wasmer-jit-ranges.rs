// Included only in the staged profiling build. CodeMemory drops this field
// before unmapping the executable pages.
struct JitRanges {
    id: u64,
    path: std::path::PathBuf,
}

static JIT_EVENT_LOCK: std::sync::Mutex<u64> = std::sync::Mutex::new(0);

impl JitRanges {
    fn register(functions: &[&mut [VMFunctionBody]], function_count: usize) -> std::io::Result<Option<Self>> {
        use std::io::Write as _;
        let Some(path) = std::env::var_os("WBB_JIT_RANGES").map(std::path::PathBuf::from) else {
            return Ok(None);
        };
        let mut next_id = JIT_EVENT_LOCK.lock().expect("E3 JIT event lock");
        let id = *next_id;
        *next_id += 1;
        let mut out = std::io::BufWriter::new(std::fs::OpenOptions::new().append(true).open(&path)?);
        writeln!(out, "A {} {id} {}", Self::monotonic_ns()?, functions.len())?;
        for (i, function) in functions.iter().enumerate() {
            let kind = if i < function_count { "function" } else { "glue" };
            writeln!(out, "{:x} {:x} {kind}", function.as_ptr() as usize, function.len())?;
        }
        out.flush()?;
        Ok(Some(Self { id, path }))
    }

    fn monotonic_ns() -> std::io::Result<i64> {
        let mut time = libc::timespec { tv_sec: 0, tv_nsec: 0 };
        if unsafe { libc::clock_gettime(libc::CLOCK_MONOTONIC, &mut time) } != 0 {
            return Err(std::io::Error::last_os_error());
        }
        Ok(time.tv_sec * 1_000_000_000 + time.tv_nsec)
    }
}

impl Drop for JitRanges {
    fn drop(&mut self) {
        use std::io::Write as _;
        let _lock = JIT_EVENT_LOCK.lock().expect("E3 JIT event lock");
        let result = (|| -> std::io::Result<()> {
            let mut out = std::fs::OpenOptions::new().append(true).open(&self.path)?;
            writeln!(out, "F {} {}", Self::monotonic_ns()?, self.id)
        })();
        result.expect("write E3 JIT free event");
    }
}
