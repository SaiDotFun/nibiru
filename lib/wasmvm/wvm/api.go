package wvm

// ExpectedVersion identifies the native ABI shared by Go and libwasmvm.
// Keep this in sync with libwasmvm/Cargo.toml.
const ExpectedVersion = "1.5.10-nibiru.2"

type (
	HumanizeAddress     func([]byte) (string, uint64, error)
	CanonicalizeAddress func(string) ([]byte, uint64, error)
)

type GoAPI struct {
	HumanAddress     HumanizeAddress
	CanonicalAddress CanonicalizeAddress
}
