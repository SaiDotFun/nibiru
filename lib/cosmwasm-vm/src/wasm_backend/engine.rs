use std::sync::Arc;
use wasmer::sys::BaseTunables;
#[cfg(feature = "cranelift")]
use wasmer::sys::Cranelift as ActiveCompiler;
#[cfg(not(feature = "cranelift"))]
use wasmer::sys::Singlepass as ActiveCompiler;
use wasmer::sys::{
    CompilerConfig, Cranelift, EngineBuilder, NativeEngineExt, Singlepass,
};
use wasmer::{wasmparser::Operator, Engine, Pages, WASM_PAGE_SIZE};
use wasmer_types::target::{Architecture, CpuFeature, Target, Triple};

use crate::size::Size;

use super::gatekeeper::Gatekeeper;
use super::limiting_tunables::LimitingTunables;
use super::metering::{is_accounting, Metering};
use super::stack_limit::{StackLimit, NATIVE_STACK_SIZE};

/// WebAssembly linear memory objects have sizes measured in pages. Each page
/// is 65536 (2^16) bytes. In WebAssembly version 1, a linear memory can have at
/// most 65536 pages, for a total of 2^32 bytes (4 gibibytes).
/// https://github.com/WebAssembly/memory64/blob/master/proposals/memory64/Overview.md
const MAX_WASM_PAGES: u32 = 65536;

fn cost(operator: &Operator) -> u64 {
    // A flat fee for each operation
    // The target is 1 Teragas per millisecond (see GAS.md).
    //
    // In https://github.com/CosmWasm/cosmwasm/pull/1042 a profiler is developed to
    // identify runtime differences between different Wasm operation, but this is not yet
    // precise enough to derive insights from it.
    const GAS_PER_OPERATION: u64 = 115_000;

    if is_accounting(operator) {
        GAS_PER_OPERATION * 14
    } else {
        GAS_PER_OPERATION
    }
}

/// Creates an engine without a compiler.
/// This is used to run modules compiled before.
pub fn make_runtime_engine(memory_limit: Option<Size>) -> Engine {
    wasmer::sys::vm::set_stack_size(NATIVE_STACK_SIZE);
    let mut engine = Engine::headless();
    if let Some(limit) = memory_limit {
        let base = BaseTunables::new();
        let tunables = LimitingTunables::new(base, limit_to_pages(limit));
        engine.set_tunables(tunables);
    }
    engine
}

/// Creates an Engine with a compiler attached. Use this when compiling Wasm to a module.
pub fn make_compiling_engine(memory_limit: Option<Size>) -> Engine {
    make_compiling_engine_for_target(memory_limit, None)
}

pub(crate) fn cranelift_target(triple: Triple) -> Target {
    // SSE2 is mandatory on x86-64. On AArch64, use the compiler's base ISA
    // with no optional extensions.
    let mut features = CpuFeature::set();
    if triple.architecture == Architecture::X86_64 {
        features.insert(CpuFeature::SSE2);
    }
    Target::new(triple, features)
}

/// Adds the middlewares every module is compiled with.
fn configured<C: CompilerConfig>(mut compiler: C) -> C {
    wasmer::sys::vm::set_stack_size(NATIVE_STACK_SIZE);
    let gas_limit = 0;
    let deterministic = Arc::new(Gatekeeper::default());
    let metering = Arc::new(Metering::new(gas_limit, cost));

    compiler.push_middleware(deterministic);
    compiler.push_middleware(metering);
    // After metering, so the operators it adds cost no gas.
    compiler.push_middleware(Arc::new(StackLimit::default()));
    compiler
}

fn singlepass_engine() -> Engine {
    let mut compiler = Singlepass::default();
    compiler.canonicalize_nans(true);
    Engine::from(configured(compiler))
}

fn cranelift_engine(host: Option<Target>) -> Engine {
    let triple =
        host.map_or_else(Triple::host, |target| target.triple().clone());
    let mut compiler = Cranelift::default();
    compiler.canonicalize_nans(true);
    Engine::from(
        EngineBuilder::new(configured(compiler))
            .set_target(Some(cranelift_target(triple))),
    )
}

fn limited(mut engine: Engine, memory_limit: Option<Size>) -> Engine {
    if let Some(limit) = memory_limit {
        let base = BaseTunables::new();
        let tunables = LimitingTunables::new(base, limit_to_pages(limit));
        engine.set_tunables(tunables);
    }
    engine
}

fn make_compiling_engine_for_target(
    memory_limit: Option<Size>,
    host: Option<Target>,
) -> Engine {
    #[cfg(feature = "cranelift")]
    let engine = cranelift_engine(host);
    #[cfg(not(feature = "cranelift"))]
    let engine = {
        debug_assert!(host.is_none());
        singlepass_engine()
    };
    limited(engine, memory_limit)
}

/// Creates a compiling engine for each compiler, Singlepass first, whatever
/// compiler this build uses. Tests use it to compare the two.
pub fn make_compiling_engines(memory_limit: Option<Size>) -> [Engine; 2] {
    [singlepass_engine(), cranelift_engine(None)]
        .map(|engine| limited(engine, memory_limit))
}

/// Returns the compiler name and its vendored Wasmer version.
pub fn compiler_info() -> (String, &'static str) {
    let config = Box::new(ActiveCompiler::default());
    (config.compiler().name().to_owned(), wasmer_types::VERSION)
}

fn limit_to_pages(limit: Size) -> Pages {
    // round down to ensure the limit is less than or equal to the config
    let limit_in_pages: usize = limit.0 / WASM_PAGE_SIZE;

    let capped = match u32::try_from(limit_in_pages) {
        Ok(x) => std::cmp::min(x, MAX_WASM_PAGES),
        // The only case where TryFromIntError can happen is when
        // limit_in_pages exceeds the u32 range. In this case it is way
        // larger than MAX_WASM_PAGES and needs to be capped.
        Err(_too_large) => MAX_WASM_PAGES,
    };
    Pages(capped)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(all(
        feature = "cranelift",
        any(target_arch = "x86_64", target_arch = "aarch64")
    ))]
    #[test]
    fn cranelift_artifact_ignores_detected_cpu_features() {
        let wasm = wat::parse_str("(module (func (export \"popcnt\") (param i64) (result i64) local.get 0 i64.popcnt))").unwrap();
        let triple = Triple::host();
        let baseline = cranelift_target(triple.clone());
        let mut features = *baseline.cpu_features();
        if triple.architecture == Architecture::X86_64 {
            features.insert(CpuFeature::POPCNT);
        } else {
            features.insert(CpuFeature::NEON);
        }
        let richer_host = Target::new(triple, features);
        assert_ne!(baseline, richer_host);
        let artifact = |engine: Engine| {
            assert_eq!(engine.target(), &baseline);
            super::super::compile(&engine, &wasm)
                .unwrap()
                .serialize()
                .unwrap()
        };
        let expected = artifact(make_compiling_engine(None));
        for host in [&baseline, &richer_host] {
            assert_eq!(
                expected,
                artifact(make_compiling_engine_for_target(
                    None,
                    Some(host.clone())
                ))
            );
        }
    }

    #[cfg(feature = "cranelift")]
    #[test]
    fn cranelift_x86_baseline_ignores_extended_cpu_features() {
        let triple: Triple = "x86_64-unknown-linux-gnu".parse().unwrap();
        let baseline = cranelift_target(triple.clone());
        let mut features = *baseline.cpu_features();
        for feature in [
            CpuFeature::SSE3,
            CpuFeature::SSSE3,
            CpuFeature::SSE41,
            CpuFeature::SSE42,
            CpuFeature::POPCNT,
            CpuFeature::AVX,
            CpuFeature::AVX2,
            CpuFeature::BMI1,
            CpuFeature::BMI2,
        ] {
            features.insert(feature);
        }
        let extended = Target::new(triple, features);
        let wasm = wat::parse_str(
            r#"(module
                (func (export "bits") (param i64) (result i64)
                    local.get 0 i64.popcnt local.get 0 i64.ctz i64.add))"#,
        )
        .unwrap();
        let artifact = |engine: Engine| {
            super::super::compile(&engine, &wasm)
                .unwrap()
                .serialize()
                .unwrap()
        };

        let with_host_features = |host| {
            artifact(Engine::from(
                EngineBuilder::new(ActiveCompiler::default())
                    .set_target(Some(host)),
            ))
        };
        // The raw control must actually emit POPCNT when the ISA enables it.
        let has_popcnt =
            |bytes: &[u8]| bytes.windows(2).any(|op| op == [0x0f, 0xb8]);
        assert!(!has_popcnt(&with_host_features(baseline.clone())));
        assert!(has_popcnt(&with_host_features(extended.clone())));

        assert_eq!(
            artifact(make_compiling_engine_for_target(None, Some(baseline))),
            artifact(make_compiling_engine_for_target(None, Some(extended))),
        );
    }

    fn instantiate(wat: &str) -> (wasmer::Store, wasmer::Instance) {
        let mut store =
            wasmer::Store::new(make_compiling_engine(Some(Size::mebi(16))));
        let wasm = wat::parse_str(wat).unwrap();
        let module = wasmer::Module::new(&store, wasm).unwrap();
        let instance =
            wasmer::Instance::new(&mut store, &module, &wasmer::imports! {})
                .unwrap();
        instance
            .exports
            .get_global("wasmer_metering_remaining_points")
            .unwrap()
            .set(&mut store, wasmer::Value::I64(i64::MAX))
            .unwrap();
        (store, instance)
    }

    #[test]
    fn large_effective_memory_addresses_trap_and_instance_recovers() {
        // Wasm32 addresses plus unsigned static offsets can approach 8 GiB.
        // Exercise both reads and writes through the production engine/middleware.
        for offset in [0u32, 0x8000_0000, 0xffff_ffff] {
            let wat = format!(
                r#"(module (memory 1)
                (func (export "load") (param i32) (result i32)
                    local.get 0 i32.load offset={offset})
                (func (export "store") (param i32)
                    local.get 0 i32.const 17 i32.store offset={offset})
                (func (export "valid") (result i32)
                    i32.const 0 i32.const 42 i32.store
                    i32.const 0 i32.load))"#
            );
            let (mut store, instance) = instantiate(&wat);
            let load = instance
                .exports
                .get_typed_function::<i32, i32>(&store, "load")
                .unwrap();
            let write = instance
                .exports
                .get_typed_function::<i32, ()>(&store, "store")
                .unwrap();
            let valid = instance
                .exports
                .get_typed_function::<(), i32>(&store, "valid")
                .unwrap();
            for address in [0x7fff_ffffu32, 0xffff_ffff] {
                assert!(load
                    .call(&mut store, address as i32)
                    .unwrap_err()
                    .to_string()
                    .contains("out of bounds"));
                assert!(write
                    .call(&mut store, address as i32)
                    .unwrap_err()
                    .to_string()
                    .contains("out of bounds"));
                assert_eq!(valid.call(&mut store).unwrap(), 42);
            }
        }
    }

    #[test]
    fn large_integer_division_function_compiles_and_traps() {
        // This exceeds ARM64 CBZ range: restoring the short branch produces
        // ImpossibleRelocation during assembler finalization.
        let mut body =
            String::from("local.get 0 local.get 1 i64.div_u local.set 0 ");
        for _ in 0..100000 {
            body.push_str("local.get 0 i64.const 1 i64.add local.set 0 ");
        }
        body.push_str("local.get 0");
        let wat = format!("(module (func (export \"divide\") (param i64 i64) (result i64) {body}))");
        let (mut store, instance) = instantiate(&wat);
        let divide = instance
            .exports
            .get_typed_function::<(i64, i64), i64>(&store, "divide")
            .unwrap();
        assert_eq!(divide.call(&mut store, 100, 2).unwrap(), 100050);
        assert!(divide.call(&mut store, 100, 0).is_err());
        assert_eq!(divide.call(&mut store, 100, 2).unwrap(), 100050);
    }

    #[test]
    fn large_branch_table_takes_the_selected_branch() {
        // More than 2^18 entries: Cranelift before 0.135.7 emitted a
        // wrong ARM64 branch for tables of this size.
        const ENTRIES: u32 = 300_000;
        let labels: String =
            (0..ENTRIES).map(|i| format!("{} ", i % 3)).collect();
        let wat = format!(
            r#"(module (func (export "pick") (param i32) (result i32)
                block block block block
                    local.get 0
                    br_table {labels} 3
                end i32.const 10 return
                end i32.const 11 return
                end i32.const 12 return
                end i32.const 13))"#
        );
        if cfg!(all(target_arch = "aarch64", not(feature = "cranelift"))) {
            // Singlepass on ARM64 rejects a table this large at compile
            // time, so no branch can be taken.
            let engine = make_compiling_engine(Some(Size::mebi(16)));
            let wasm = wat::parse_str(&wat).unwrap();
            let err = wasmer::Module::new(&engine, wasm).unwrap_err();
            assert!(err.to_string().contains("ImpossibleRelocation"));
            return;
        }
        let (mut store, instance) = instantiate(&wat);
        let pick = instance
            .exports
            .get_typed_function::<i32, i32>(&store, "pick")
            .unwrap();
        let edges = [ENTRIES - 2, ENTRIES - 1, ENTRIES, ENTRIES + 1, u32::MAX];
        for index in (0..ENTRIES).step_by(997).chain(edges) {
            let expected = if index < ENTRIES { 10 + index % 3 } else { 13 };
            assert_eq!(
                pick.call(&mut store, index as i32).unwrap(),
                expected as i32,
                "index {index}"
            );
        }
    }

    #[test]
    fn limit_to_pages_works() {
        // rounds down
        assert_eq!(limit_to_pages(Size(0)), Pages(0));
        assert_eq!(limit_to_pages(Size(1)), Pages(0));
        assert_eq!(limit_to_pages(Size::kibi(63)), Pages(0));
        assert_eq!(limit_to_pages(Size::kibi(64)), Pages(1));
        assert_eq!(limit_to_pages(Size::kibi(65)), Pages(1));
        assert_eq!(limit_to_pages(Size(u32::MAX as usize)), Pages(65535));
        // caps at 4 GiB
        assert_eq!(limit_to_pages(Size::gibi(3)), Pages(49152));
        assert_eq!(limit_to_pages(Size::gibi(4)), Pages(65536));
        assert_eq!(limit_to_pages(Size::gibi(5)), Pages(65536));
        assert_eq!(limit_to_pages(Size(usize::MAX)), Pages(65536));
    }
}
