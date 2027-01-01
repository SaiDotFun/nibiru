package icatypes

import (
	"errors"
	"strings"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	crypto "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types"
)

// An existing host account stays in x/auth. Its controller cannot sign
// locally, so never inherit the writable setters from BaseAccount.
func (*InterchainAccount) SetPubKey(crypto.PubKey) error {
	return errors.New("cannot set public key for interchain account")
}

func (*InterchainAccount) SetSequence(uint64) error {
	return errors.New("cannot set sequence number for interchain account")
}

func (a *InterchainAccount) Validate() error {
	if a.BaseAccount == nil || strings.TrimSpace(a.AccountOwner) == "" {
		return errors.New("interchain account requires a base account and owner")
	}
	return a.BaseAccount.Validate()
}

func (a *InterchainAccount) UnpackInterfaces(unpacker codectypes.AnyUnpacker) error {
	if a.BaseAccount == nil {
		return errors.New("missing interchain base account")
	}
	return a.BaseAccount.UnpackInterfaces(unpacker)
}
