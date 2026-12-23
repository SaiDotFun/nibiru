package app

import (
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/std"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/tx"
	crisistypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis/types"
	paramproposal "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params/types/proposal"

	oracletypes "github.com/NibiruChain/nibiru/v2/x/oracle/types"
)

// EncodingConfig specifies the concrete encoding types to use for a given app.
// This is provided for compatibility between protobuf and amino implementations.
type EncodingConfig struct {
	InterfaceRegistry types.InterfaceRegistry
	Codec             codec.Codec
	TxConfig          client.TxConfig
	Amino             *codec.LegacyAmino
}

// MakeEncodingConfig creates an EncodingConfig for an amino based test configuration.
func MakeEncodingConfig() EncodingConfig {
	amino := codec.NewLegacyAmino()
	interfaceRegistry := types.NewInterfaceRegistry()
	marshaler := codec.NewProtoCodec(interfaceRegistry)
	txCfg := tx.NewTxConfig(marshaler, tx.DefaultSignModes)

	encodingConfig := EncodingConfig{
		InterfaceRegistry: interfaceRegistry,
		Codec:             marshaler,
		TxConfig:          txCfg,
		Amino:             amino,
	}

	std.RegisterLegacyAminoCodec(encodingConfig.Amino)
	std.RegisterInterfaces(encodingConfig.InterfaceRegistry)
	ModuleBasics.RegisterLegacyAminoCodec(encodingConfig.Amino)
	ModuleBasics.RegisterInterfaces(encodingConfig.InterfaceRegistry)
	RegisterRetiredTypes(encodingConfig.Amino, encodingConfig.InterfaceRegistry)
	registerRetiredIBCTypes(encodingConfig.InterfaceRegistry)
	return encodingConfig
}

// RegisterRetiredTypes registers the messages of removed modules (crisis,
// oracle) and params change proposals, so transactions in old blocks and
// stored governance proposals still decode. No handler runs them.
func RegisterRetiredTypes(amino *codec.LegacyAmino, registry types.InterfaceRegistry) {
	crisistypes.RegisterLegacyAminoCodec(amino)
	crisistypes.RegisterInterfaces(registry)
	oracletypes.RegisterLegacyAminoCodec(amino)
	oracletypes.RegisterInterfaces(registry)
	paramproposal.RegisterLegacyAminoCodec(amino)
	paramproposal.RegisterInterfaces(registry)
}
