// Package ibclegacy decodes accounts, transactions, proposals and grants
// written before IBC retirement. The auth keeper still reads existing host
// accounts. Retired messages fail ValidateBasic and have no execution route.
//
// The generated protobuf files retain their original wire formats and type
// names. Only Go package names and imports changed when lib/ibc-go retired.
package ibclegacy

import (
	gogoproto "github.com/cosmos/gogoproto/proto"

	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/channel"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/client"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/commitment"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/connection"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/icacontroller"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/icahost"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/icatypes"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/localhost"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/solomachine"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/tendermint"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/transfer"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/wasmclient"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/msgservice"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	govv1beta1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1beta1"
)

// Packed is the interface of every IBC type that only appears packed in an
// Any inside another IBC message: light client states and headers, proofs,
// and interchain account packets.
type Packed interface{ gogoproto.Message }

// RegisterInterfaces registers the retired IBC types with the registry.
func RegisterInterfaces(registry codectypes.InterfaceRegistry) {
	msgservice.RegisterMsgServiceDesc(registry, client.MsgServiceDesc())
	msgservice.RegisterMsgServiceDesc(registry, connection.MsgServiceDesc())
	msgservice.RegisterMsgServiceDesc(registry, channel.MsgServiceDesc())
	msgservice.RegisterMsgServiceDesc(registry, transfer.MsgServiceDesc())
	msgservice.RegisterMsgServiceDesc(registry, icacontroller.MsgServiceDesc())
	msgservice.RegisterMsgServiceDesc(registry, icahost.MsgServiceDesc())
	msgservice.RegisterMsgServiceDesc(registry, wasmclient.MsgServiceDesc())

	registry.RegisterImplementations((*authtypes.AccountI)(nil), &icatypes.InterchainAccount{})
	registry.RegisterImplementations((*authtypes.GenesisAccount)(nil), &icatypes.InterchainAccount{})
	registry.RegisterImplementations((*govv1beta1.Content)(nil),
		&client.ClientUpdateProposal{},
		&client.UpgradeProposal{},
	)
	registry.RegisterImplementations((*authz.Authorization)(nil),
		&transfer.TransferAuthorization{},
	)

	registry.RegisterInterface("ibc.legacy.Packed", (*Packed)(nil),
		&tendermint.ClientState{},
		&tendermint.ConsensusState{},
		&tendermint.Header{},
		&tendermint.Misbehaviour{},
		&localhost.ClientState{},
		&solomachine.ClientState{},
		&solomachine.ConsensusState{},
		&solomachine.Header{},
		&solomachine.Misbehaviour{},
		&wasmclient.ClientState{},
		&wasmclient.ConsensusState{},
		&wasmclient.ClientMessage{},
		&commitment.MerkleRoot{},
		&commitment.MerklePrefix{},
		&commitment.MerklePath{},
		&commitment.MerkleProof{},
		&icatypes.InterchainAccountPacketData{},
		&icatypes.CosmosTx{},
	)
}
