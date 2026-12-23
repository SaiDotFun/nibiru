package types

import (
	"bytes"
	"regexp"
	"strings"

	sdkioerrors "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/errors"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func (s Sequence) ValidateBasic() error {
	// Import writes IDKey directly into the Wasm store. Keep it out of other namespaces.
	if !bytes.Equal(s.IDKey, KeySequenceCodeID) && !bytes.Equal(s.IDKey, KeySequenceInstanceID) {
		return ErrInvalid.Wrap("unknown sequence key")
	}
	return nil
}

func (s GenesisState) ValidateBasic() error {
	if err := s.Params.ValidateBasic(); err != nil {
		return sdkioerrors.Wrap(err, "params")
	}
	for i := range s.Codes {
		if err := s.Codes[i].ValidateBasic(); err != nil {
			return sdkioerrors.Wrapf(err, "code: %d", i)
		}
	}
	roles := make(map[string]bool)
	for i := range s.Contracts {
		if role := s.Contracts[i].XRole; role != "" {
			if roles[role] {
				return ErrDuplicate.Wrapf("X contract role %q", role)
			}
			roles[role] = true
		}
		if err := s.Contracts[i].ValidateBasic(); err != nil {
			return sdkioerrors.Wrapf(err, "contract: %d", i)
		}
	}
	for i := range s.Sequences {
		if err := s.Sequences[i].ValidateBasic(); err != nil {
			return sdkioerrors.Wrapf(err, "sequence: %d", i)
		}
	}

	return nil
}

func (c Code) ValidateBasic() error {
	if c.CodeID == 0 {
		return sdkioerrors.Wrap(ErrEmpty, "code id")
	}
	if err := c.CodeInfo.ValidateBasic(); err != nil {
		return sdkioerrors.Wrap(err, "code info")
	}
	if err := validateWasmCode(c.CodeBytes, MaxProposalWasmSize); err != nil {
		return sdkioerrors.Wrap(err, "code bytes")
	}
	return nil
}

func (c Contract) ValidateBasic() error {
	addr, err := sdk.AccAddressFromBech32(c.ContractAddress)
	if err != nil {
		return sdkioerrors.Wrap(err, "contract address")
	}
	if c.XRole != "" {
		if err := ValidateXContract(c.XRole, addr, c.ContractInfo); err != nil {
			return err
		}
	}
	if c.XGrant != nil {
		if c.XRole == "" {
			return ErrInvalid.Wrap("X grant without X role")
		}
		if err := c.XGrant.Validate(); err != nil {
			return err
		}
	}
	if err := c.ContractInfo.ValidateBasic(); err != nil {
		return sdkioerrors.Wrap(err, "contract info")
	}

	if c.ContractInfo.Created == nil {
		return sdkioerrors.Wrap(ErrInvalid, "created must not be empty")
	}
	for i := range c.ContractState {
		if err := c.ContractState[i].ValidateBasic(); err != nil {
			return sdkioerrors.Wrapf(err, "contract state %d", i)
		}
	}
	if len(c.ContractCodeHistory) == 0 {
		return ErrEmpty.Wrap("code history")
	}
	for i, v := range c.ContractCodeHistory {
		if err := v.ValidateBasic(); err != nil {
			return sdkioerrors.Wrapf(err, "code history element %d", i)
		}
	}
	return nil
}

// ValidateGenesis performs basic validation of supply genesis data returning an
// error for any failed validation criteria.
func ValidateGenesis(data GenesisState) error {
	return data.ValidateBasic()
}

var _ codectypes.UnpackInterfacesMessage = GenesisState{}

// UnpackInterfaces implements codectypes.UnpackInterfaces
func (s GenesisState) UnpackInterfaces(unpacker codectypes.AnyUnpacker) error {
	for _, v := range s.Contracts {
		if err := v.UnpackInterfaces(unpacker); err != nil {
			return err
		}
	}
	return nil
}

var _ codectypes.UnpackInterfacesMessage = &Contract{}

// UnpackInterfaces implements codectypes.UnpackInterfaces
func (c *Contract) UnpackInterfaces(unpacker codectypes.AnyUnpacker) error {
	return c.ContractInfo.UnpackInterfaces(unpacker)
}

// Validate checks that operations on module funds name a module account,
// that the module is not a Go adapter's identity, and that denom patterns are
// a valid denom, optionally followed by "*". Only Metadata may hold a bare
// "*" (every denom).
func (g XGrant) Validate() error {
	usesModule := len(g.Mint) > 0 || len(g.Burn) > 0 || len(g.BurnFromAny) > 0 || g.SendFromModule || g.ActAsModule
	if g.Module == "" && usesModule {
		return ErrInvalid.Wrap("X grant needs a module account")
	}
	if strings.HasSuffix(g.Module, "-adapter") {
		return ErrInvalid.Wrapf("X grant module %q is a Go adapter identity", g.Module)
	}
	for i, patterns := range [][]string{g.Metadata, g.Mint, g.Burn, g.BurnFromAny} {
		for _, p := range patterns {
			if p == "*" && i == 0 {
				continue
			}
			if err := sdk.ValidateDenom(strings.TrimSuffix(p, "*")); err != nil {
				return ErrInvalid.Wrapf("X grant denom %q: %s", p, err)
			}
		}
	}
	return nil
}

var xRolePattern = regexp.MustCompile(`^x/[a-z][a-z0-9_]*$`)

// ValidateXContract excludes user-controlled instances from protocol authority.
func ValidateXContract(role string, addr sdk.AccAddress, info ContractInfo) error {
	if !xRolePattern.MatchString(role) || len(addr) != ContractAddrLen || info.Admin != "" {
		return ErrInvalid.Wrapf("invalid X contract role %q, address or admin", role)
	}
	return nil
}
