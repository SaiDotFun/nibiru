// Package main runs a standalone IBC inventory against a height-pinned Nibiru genesis export.
package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	transfertypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/transfer/types"
	channeltypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/04-channel/types"
	host "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/24-host"
)

type Report struct {
	ChainID           string             `json:"chain_id"`
	Height            int64              `json:"height,string"`
	DenomTraces       []DenomTrace       `json:"denom_traces"`
	EscrowAccounts    []EscrowAccount    `json:"escrow_accounts"`
	PacketCommitments []PacketCommitment `json:"packet_commitments"`
}

type DenomTrace struct {
	Denom      string  `json:"denom"`
	Path       string  `json:"path"`
	BaseDenom  string  `json:"base_denom"`
	BankSupply *string `json:"bank_supply"`
}

type ChannelKey struct {
	PortID    string `json:"port_id"`
	ChannelID string `json:"channel_id"`
}

type EscrowAccount struct {
	ChannelKey
	Address  string    `json:"address"`
	Balances sdk.Coins `json:"balances"`
}

type PacketCommitment struct {
	ChannelKey
	Sequence      uint64 `json:"sequence,string"`
	CommitmentHex string `json:"commitment_hex"`
}

// ReadGenesis reads a Nibiru export at the given committed block height.
// A packet commitment describes local sender state. Its presence gives no delivery outcome.
func ReadGenesis(input io.Reader, height int64) (Report, error) {
	if height <= 0 {
		return Report{}, fmt.Errorf("snapshot height must be positive")
	}

	// Read only the fields used for the inventory. Nibiru's protobuf JSON
	// encodes 64-bit integers as strings and bytes as base64.
	var doc struct {
		ChainID       string `json:"chain_id"`
		InitialHeight int64  `json:"initial_height,string"`
		AppState      struct {
			Transfer struct {
				PortID string               `json:"port_id"`
				Traces transfertypes.Traces `json:"denom_traces"`
			} `json:"transfer"`
			IBC struct {
				ChannelGenesis struct {
					Channels    []ChannelKey `json:"channels"`
					Commitments []struct {
						ChannelKey
						Sequence uint64 `json:"sequence,string"`
						Data     []byte `json:"data"`
					} `json:"commitments"`
				} `json:"channel_genesis"`
			} `json:"ibc"`
			Bank struct {
				Balances []banktypes.Balance `json:"balances"`
				Supply   sdk.Coins           `json:"supply"`
			} `json:"bank"`
		} `json:"app_state"`
	}
	decoder := json.NewDecoder(input)
	if err := decoder.Decode(&doc); err != nil {
		return Report{}, fmt.Errorf("read genesis export: %w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return Report{}, fmt.Errorf("expected a single genesis JSON document")
	}
	if strings.TrimSpace(doc.ChainID) == "" {
		return Report{}, fmt.Errorf("missing chain_id")
	}
	if doc.InitialHeight <= 1 || doc.InitialHeight-1 != height {
		return Report{}, fmt.Errorf("initial_height %d does not match snapshot height %d plus one", doc.InitialHeight, height)
	}

	transfer := doc.AppState.Transfer
	channel := doc.AppState.IBC.ChannelGenesis
	bank := doc.AppState.Bank
	if transfer.Traces == nil || channel.Channels == nil || channel.Commitments == nil || bank.Balances == nil {
		return Report{}, fmt.Errorf("export must contain transfer.denom_traces, ibc.channel_genesis.channels, ibc.channel_genesis.commitments, and bank.balances arrays")
	}
	if err := host.PortIdentifierValidator(transfer.PortID); err != nil {
		return Report{}, fmt.Errorf("transfer.port_id: %w", err)
	}
	if err := transfer.Traces.Validate(); err != nil {
		return Report{}, err
	}
	if err := sortAndValidateCoins(bank.Supply); err != nil {
		return Report{}, fmt.Errorf("bank.supply: %w", err)
	}

	report := Report{
		ChainID:           doc.ChainID,
		Height:            height,
		DenomTraces:       make([]DenomTrace, 0, len(transfer.Traces)),
		EscrowAccounts:    []EscrowAccount{},
		PacketCommitments: make([]PacketCommitment, 0, len(channel.Commitments)),
	}
	for _, trace := range transfer.Traces {
		denom := trace.IBCDenom()
		row := DenomTrace{Denom: denom, Path: trace.Path, BaseDenom: trace.BaseDenom}
		if bank.Supply != nil && !trace.IsNativeDenom() {
			amount := bank.Supply.AmountOf(denom).String()
			row.BankSupply = &amount
		}
		report.DenomTraces = append(report.DenomTraces, row)
	}
	slices.SortFunc(report.DenomTraces, func(a, b DenomTrace) int {
		return cmp.Or(cmp.Compare(a.Denom, b.Denom), cmp.Compare(a.Path, b.Path), cmp.Compare(a.BaseDenom, b.BaseDenom))
	})

	channelKeys := make(map[ChannelKey]bool, len(channel.Channels))
	escrowIndices := make(map[string]int)
	for _, key := range channel.Channels {
		if err := host.PortIdentifierValidator(key.PortID); err != nil {
			return Report{}, fmt.Errorf("channel port_id: %w", err)
		}
		if err := host.ChannelIdentifierValidator(key.ChannelID); err != nil {
			return Report{}, fmt.Errorf("channel channel_id: %w", err)
		}
		if channelKeys[key] {
			return Report{}, fmt.Errorf("duplicate channel %s/%s", key.PortID, key.ChannelID)
		}
		channelKeys[key] = true
		if key.PortID != transfer.PortID {
			continue
		}
		address, err := sdk.Bech32ifyAddressBytes(appconst.AccountAddressPrefix, transfertypes.GetEscrowAddress(key.PortID, key.ChannelID))
		if err != nil {
			return Report{}, err
		}
		escrowIndices[address] = len(report.EscrowAccounts)
		report.EscrowAccounts = append(report.EscrowAccounts, EscrowAccount{ChannelKey: key, Address: address})
	}
	for _, balance := range bank.Balances {
		if balance.Address == "" || balance.Coins == nil {
			return Report{}, fmt.Errorf("bank balance must contain an address and coins array")
		}
		index, found := escrowIndices[strings.ToLower(balance.Address)]
		if !found {
			continue
		}
		account := &report.EscrowAccounts[index]
		if balance.Address != account.Address {
			return Report{}, fmt.Errorf("non-canonical escrow address %s", balance.Address)
		}
		if account.Balances != nil {
			return Report{}, fmt.Errorf("duplicate bank balance entry for %s", balance.Address)
		}
		if err := sortAndValidateCoins(balance.Coins); err != nil {
			return Report{}, fmt.Errorf("bank balance for %s: %w", balance.Address, err)
		}
		account.Balances = balance.Coins
	}
	for i := range report.EscrowAccounts {
		if report.EscrowAccounts[i].Balances == nil {
			report.EscrowAccounts[i].Balances = sdk.Coins{}
		}
	}
	slices.SortFunc(report.EscrowAccounts, func(a, b EscrowAccount) int {
		return compareChannels(a.ChannelKey, b.ChannelKey)
	})

	for _, commitment := range channel.Commitments {
		id := channeltypes.NewPacketID(commitment.PortID, commitment.ChannelID, commitment.Sequence)
		if err := id.Validate(); err != nil {
			return Report{}, fmt.Errorf("packet commitment: %w", err)
		}
		if len(commitment.Data) != sha256.Size {
			return Report{}, fmt.Errorf("invalid commitment hash for %s/%s/%d", id.PortId, id.ChannelId, id.Sequence)
		}
		report.PacketCommitments = append(report.PacketCommitments, PacketCommitment{
			ChannelKey:    commitment.ChannelKey,
			Sequence:      commitment.Sequence,
			CommitmentHex: hex.EncodeToString(commitment.Data),
		})
	}
	slices.SortFunc(report.PacketCommitments, func(a, b PacketCommitment) int {
		return cmp.Or(compareChannels(a.ChannelKey, b.ChannelKey), cmp.Compare(a.Sequence, b.Sequence))
	})
	for i := 1; i < len(report.PacketCommitments); i++ {
		previous, current := report.PacketCommitments[i-1], report.PacketCommitments[i]
		if current.ChannelKey == previous.ChannelKey && current.Sequence == previous.Sequence {
			return Report{}, fmt.Errorf("duplicate packet commitment for %s/%s/%d", current.PortID, current.ChannelID, current.Sequence)
		}
	}
	return report, nil
}

func compareChannels(a, b ChannelKey) int {
	return cmp.Or(cmp.Compare(a.PortID, b.PortID), cmp.Compare(a.ChannelID, b.ChannelID))
}

func sortAndValidateCoins(coins sdk.Coins) error {
	for _, coin := range coins {
		if coin.Amount.IsNil() {
			return fmt.Errorf("missing amount for %s", coin.Denom)
		}
	}
	return coins.Sort().Validate()
}
