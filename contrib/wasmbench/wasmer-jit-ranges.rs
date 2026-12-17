        // Injected only into the staged E3 profiling build. The slices exclude
        // alignment padding and distinguish local functions from trampolines.
        if let Some(path) = std::env::var_os("WBB_JIT_RANGES") {
            use std::io::Write as _;
            let dump = (|| -> std::io::Result<()> {
                let file = std::fs::OpenOptions::new().create(true).append(true).open(path)?;
                let mut file = std::io::BufWriter::new(file);
                for (i, function) in allocated_functions.iter().enumerate() {
                    let kind = if i < functions_len { "function" } else { "glue" };
                    writeln!(file, "{:x} {:x} {kind}", function.as_ptr() as usize, function.len())?;
                }
                file.flush()
            })();
            dump.map_err(|e| CompileError::Resource(format!("write E3 JIT ranges: {e}")))?;
        }
