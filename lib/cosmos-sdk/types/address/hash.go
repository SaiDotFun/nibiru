package address

import (
	"crypto/sha256"

	"github.com/NibiruChain/nibiru/v2/bft/crypto"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/internal/conv"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
)

// Len is the length of base addresses
const Len = sha256.Size

// Hash creates a new address from address type and key.
// The functions should only be used by new types defining their own address function
// (eg public keys).
func Hash(typ string, key []byte) []byte {
	hasher := sha256.New()
	_, err := hasher.Write(conv.UnsafeStrToBytes(typ))
	// the error always nil, it's here only to satisfy the io.Writer interface
	sdkerrors.AssertNil(err)
	th := hasher.Sum(nil)

	hasher.Reset()
	_, err = hasher.Write(th)
	sdkerrors.AssertNil(err)
	_, err = hasher.Write(key)
	sdkerrors.AssertNil(err)
	return hasher.Sum(nil)
}

// Module is a specialized version of a composed address for modules. Each module account
// is constructed from a module name and a sequence of derivation keys (at least one
// derivation key must be provided). The derivation keys must be unique
// in the module scope, and is usually constructed from some object id. Example, let's
// a x/dao module, and a new DAO object, it's address would be:
//
//	address.Module(dao.ModuleName, newDAO.ID)
func Module(moduleName string, derivationKeys ...[]byte) []byte {
	mKey := []byte(moduleName)
	if len(derivationKeys) == 0 { // fallback to the "traditional" ModuleAddress
		return crypto.AddressHash(mKey)
	}
	// need to append zero byte to avoid potential clash between the module name and the first
	// derivation key
	mKey = append(mKey, 0)
	addr := Hash("module", append(mKey, derivationKeys[0]...))
	for _, k := range derivationKeys[1:] {
		addr = Derive(addr, k)
	}
	return addr
}

// Derive derives a new address from the main `address` and a derivation `key`.
// This function is used to create a sub accounts. To create a module accounts use the
// `Module` function.
func Derive(address []byte, key []byte) []byte {
	return Hash(conv.UnsafeBytesToStr(address), key)
}
