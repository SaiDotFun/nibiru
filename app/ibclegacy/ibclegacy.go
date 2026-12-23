// Package ibclegacy keeps the protobuf types of the retired IBC modules so
// that transactions, proposals and grants written before IBC was removed
// still decode for queries. No keeper, handler or route uses them: every
// message fails ValidateBasic, so none can run in a new transaction.
//
// The *.pb.go files are the generated code lib/ibc-go carried, kept
// unchanged apart from import paths. Their .proto sources were deleted with
// lib/ibc-go; the types are frozen, so they are never regenerated.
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
