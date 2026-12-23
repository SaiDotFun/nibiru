use std::ffi::CString;
use std::os::raw::c_char;
use std::sync::OnceLock;

static VERSION: OnceLock<CString> = OnceLock::new();

/// Returns a version number of this library as a C string.
///
/// The string is owned by libwasmvm and must not be mutated or destroyed by the caller.
#[no_mangle]
pub extern "C" fn version_str() -> *const c_char {
    VERSION
        .get_or_init(|| {
            // Carry build metadata in the existing ABI so older bundled libraries still link.
            let (compiler, compiler_version) =
                cosmwasm_vm::internals::compiler_info();
            let target = hex::encode(env!("WASMVM_TARGET"));
            CString::new(format!(
                "{}+nibiru-wasmvm.{compiler}.{compiler_version}.{target}",
                env!("CARGO_PKG_VERSION"),
            ))
            .expect("version metadata contains no NULs")
        })
        .as_ptr()
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::ffi::CStr;

    #[test]
    fn version_works() {
        // Returns the same pointer every time
        let ptr1 = version_str();
        let ptr2 = version_str();
        assert_eq!(ptr1, ptr2);

        // Contains correct data
        let version_ptr = version_str();
        let version_str =
            unsafe { CStr::from_ptr(version_ptr) }.to_str().unwrap();
        let (version, metadata) =
            version_str.split_once("+nibiru-wasmvm.").unwrap();
        let (compiler, compiler_version) =
            cosmwasm_vm::internals::compiler_info();
        assert_eq!(
            metadata,
            format!(
                "{compiler}.{compiler_version}.{}",
                hex::encode(env!("WASMVM_TARGET"))
            )
        );

        let mut parts = version.split('-');
        let version_core = parts.next().unwrap();
        let components = version_core.split('.').collect::<Vec<_>>();
        assert_eq!(components.len(), 3);
        assert!(
            components[0].chars().all(|c| c.is_ascii_digit()),
            "Invalid major component: '{}'",
            components[0]
        );
        assert!(
            components[1].chars().all(|c| c.is_ascii_digit()),
            "Invalid minor component: '{}'",
            components[1]
        );
        assert!(
            components[2].chars().all(|c| c.is_ascii_digit()),
            "Invalid patch component: '{}'",
            components[2]
        );
        if let Some(prerelease) = parts.next() {
            assert!(prerelease
                .chars()
                .all(|c| c == '.' || c.is_ascii_alphanumeric()));
        }
        assert_eq!(parts.next(), None);
    }
}
