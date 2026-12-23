package app

import (
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	crisistypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis/types"
	paramproposal "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params/types/proposal"
	oracletypes "github.com/NibiruChain/nibiru/v2/x/oracle/types"
)

// RegisterRetiredTypes registers the messages and proposal contents of modules
// the app no longer runs, so that past transactions and stored governance
// proposals still decode. No message server handles them: a new transaction
// carrying one fails.
func RegisterRetiredTypes(
	registry codectypes.InterfaceRegistry, amino *codec.LegacyAmino,
) {
	crisistypes.RegisterInterfaces(registry)
	crisistypes.RegisterLegacyAminoCodec(amino)
	oracletypes.RegisterInterfaces(registry)
	oracletypes.RegisterLegacyAminoCodec(amino)
	paramproposal.RegisterInterfaces(registry)
	paramproposal.RegisterLegacyAminoCodec(amino)
}
