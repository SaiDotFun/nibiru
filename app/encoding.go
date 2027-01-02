package app

import (
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/transfer"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/std"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	crisistypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/feegrant"
	devgastypes "github.com/NibiruChain/nibiru/v2/x/devgas/v1/types"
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
	RegisterRetiredTypes(encodingConfig.InterfaceRegistry, encodingConfig.Amino)
	return encodingConfig
}

// RegisterRetiredTypes keeps historical transactions, accounts and proposals
// decodable after the corresponding keepers have been removed.
func RegisterRetiredTypes(registry types.InterfaceRegistry, amino *codec.LegacyAmino) {
	ibclegacy.RegisterInterfaces(registry)
	amino.RegisterConcrete(&transfer.MsgTransfer{}, "cosmos-sdk/MsgTransfer", nil)
	authz.RegisterInterfaces(registry)
	authz.RegisterLegacyAminoCodec(amino)
	feegrant.RegisterInterfaces(registry)
	feegrant.RegisterLegacyAminoCodec(amino)
	devgastypes.RegisterInterfaces(registry)
	devgastypes.RegisterLegacyAminoCodec(amino)
	crisistypes.RegisterInterfaces(registry)
	crisistypes.RegisterLegacyAminoCodec(amino)
	oracletypes.RegisterInterfaces(registry)
	oracletypes.RegisterLegacyAminoCodec(amino)
}
