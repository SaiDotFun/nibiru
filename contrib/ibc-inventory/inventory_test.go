package main

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func TestReadGenesis(t *testing.T) {
	fixture, err := os.ReadFile("testdata/genesis.json")
	require.NoError(t, err)
	report, err := ReadGenesis(bytes.NewReader(fixture), 123)
	require.NoError(t, err)
	require.Equal(t, "nibiru-fixture-1", report.ChainID)
	require.EqualValues(t, 123, report.Height)

	require.Len(t, report.DenomTraces, 2)
	absent, present := report.DenomTraces[0], report.DenomTraces[1]
	require.Equal(t, "ibc/0B69EDEC1B82B8A6AFCF40C814D1E616648316BD782216EE3FE3CDD9C6AE0280", absent.Denom)
	require.Equal(t, "transfer/channel-10/transfer/channel-5", absent.Path)
	require.Equal(t, "gamm/pool/1", absent.BaseDenom)
	require.NotNil(t, absent.BankSupply)
	require.Equal(t, "0", *absent.BankSupply)
	require.Equal(t, "ibc/9117A26BA81E29FA4F78F57DC2BD90CD3D26848101BA880445F119B22A1E254E", present.Denom)
	require.NotNil(t, present.BankSupply)
	require.Equal(t, "9007199254740993", *present.BankSupply)

	require.Len(t, report.EscrowAccounts, 2)
	empty, funded := report.EscrowAccounts[0], report.EscrowAccounts[1]
	require.Equal(t, "transfer", empty.PortID)
	require.Equal(t, "channel-10", empty.ChannelID)
	require.Equal(t, "nibi1fp9wuhq58pz53wxvv3tnrxkw8m8s6swp6sydl3", empty.Address)
	require.Empty(t, empty.Balances)
	require.Equal(t, "transfer", funded.PortID)
	require.Equal(t, "channel-2", funded.ChannelID)
	require.Equal(t, "nibi12k2pyuylm9t7ugdvz67h9pg4gmmvhn5vgrptc8", funded.Address)
	require.Len(t, funded.Balances, 2)
	require.Equal(t, present.Denom, funded.Balances[0].Denom)
	require.Equal(t, "7", funded.Balances[0].Amount.String())
	require.Equal(t, "unibi", funded.Balances[1].Denom)
	require.Equal(t, "42", funded.Balances[1].Amount.String())

	transfer := ChannelKey{PortID: "transfer", ChannelID: "channel-2"}
	wasm := ChannelKey{PortID: "wasm.test", ChannelID: "channel-3"}
	require.Equal(t, []PacketCommitment{
		{ChannelKey: transfer, Sequence: 2, CommitmentHex: strings.Repeat("0", 62) + "01"},
		{ChannelKey: transfer, Sequence: 10, CommitmentHex: strings.Repeat("0", 64)},
		{ChannelKey: wasm, Sequence: 1, CommitmentHex: strings.Repeat("0", 62) + "02"},
	}, report.PacketCommitments)

	// Reverse every input array, including coins, and compare the serialized output.
	var shuffled map[string]any
	require.NoError(t, json.Unmarshal(fixture, &shuffled))
	reverseArrays(shuffled)
	reordered, err := json.Marshal(shuffled)
	require.NoError(t, err)
	again, err := ReadGenesis(bytes.NewReader(reordered), 123)
	require.NoError(t, err)
	firstJSON, err := json.Marshal(report)
	require.NoError(t, err)
	secondJSON, err := json.Marshal(again)
	require.NoError(t, err)
	require.Equal(t, firstJSON, secondJSON)
}

func reverseArrays(node any) {
	switch value := node.(type) {
	case []any:
		slices.Reverse(value)
		for _, item := range value {
			reverseArrays(item)
		}
	case map[string]any:
		for _, item := range value {
			reverseArrays(item)
		}
	}
}

func TestReadGenesisMissingAndEmpty(t *testing.T) {
	const empty = `{
		"chain_id":"empty-1","initial_height":"2","app_state":{
			"transfer":{"port_id":"transfer","denom_traces":[]},
			"ibc":{"channel_genesis":{"channels":[],"commitments":[]}},
			"bank":{"balances":[]}
		}
	}`
	report, err := ReadGenesis(strings.NewReader(empty), 1)
	require.NoError(t, err)
	output, err := json.Marshal(report)
	require.NoError(t, err)
	require.JSONEq(t, `{"chain_id":"empty-1","height":"1","denom_traces":[],"escrow_accounts":[],"packet_commitments":[]}`, string(output))

	export := strings.Replace(empty, `"denom_traces":[]`,
		`"denom_traces":[{"path":"transfer/channel-2","base_denom":"uatom"}]`, 1)
	report, err = ReadGenesis(strings.NewReader(export), 1)
	require.NoError(t, err)
	require.Nil(t, report.DenomTraces[0].BankSupply)

	for _, tc := range []struct {
		name, input, want string
		height            int64
	}{
		{"zero height", empty, "height must be positive", 0},
		{"wrong height", empty, "does not match", 2},
		{"zero-height export", strings.Replace(empty, `"initial_height":"2"`, `"initial_height":"0"`, 1), "does not match", 1},
		{"empty file", "", "read genesis export", 1},
		{"trailing document", empty + "{}", "single genesis JSON document", 1},
		{"missing chain ID", strings.Replace(empty, `"chain_id":"empty-1",`, "", 1), "missing chain_id", 1},
		{"missing traces", strings.Replace(empty, `,"denom_traces":[]`, "", 1), "denom_traces", 1},
		{"null commitments", strings.Replace(empty, `"commitments":[]`, `"commitments":null`, 1), "commitments", 1},
		{"missing channels", strings.Replace(empty, `"channels":[],`, "", 1), "channels", 1},
		{"missing bank balances", strings.Replace(empty, `"balances":[]`, "", 1), "bank.balances", 1},
		{"missing coin amount", strings.Replace(empty, `"balances":[]`, `"balances":[],"supply":[{"denom":"unibi"}]`, 1), "missing amount", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ReadGenesis(strings.NewReader(tc.input), tc.height)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestReadGenesisInvalidEntries(t *testing.T) {
	fixture, err := os.ReadFile("testdata/genesis.json")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, original, replacement, want string
	}{
		{"zero sequence", `"sequence": "10"`, `"sequence": "0"`, "sequence cannot be 0"},
		{"short hash", strings.Repeat("A", 43) + "=", "AA==", "invalid commitment hash"},
		{"duplicate sequence", `"sequence": "10"`, `"sequence": "2"`, "duplicate packet commitment"},
		{"duplicate channel", `"channel_id": "channel-10"`, `"channel_id": "channel-2"`, "duplicate channel"},
		{"duplicate escrow balance", "nibi1krtrt5dvhnw5j46ljgah7q5f9pm3vvak5x90ms", "nibi12k2pyuylm9t7ugdvz67h9pg4gmmvhn5vgrptc8", "duplicate bank balance"},
		{"negative amount", `"amount": "42"`, `"amount": "-42"`, "amount is not positive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.Replace(string(fixture), tc.original, tc.replacement, 1)
			require.NotEqual(t, string(fixture), input)
			_, err := ReadGenesis(strings.NewReader(input), 123)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// TestICS20Derivations checks the local ICS-20 helpers against Nibiru
// mainnet values read from the public LCD at block 53051544.
func TestICS20Derivations(t *testing.T) {
	trace := denomTrace{Path: "transfer/channel-2", BaseDenom: "uusdc"}
	if got := trace.ibcDenom(); got != "ibc/F082B65C88E4B6D5EF1DB243CDA1D331D002759E938A0F5CD3FFDC5D53B3E349" {
		t.Fatalf("ibc denom %s", got)
	}
	addr, err := sdk.Bech32ifyAddressBytes(appconst.AccountAddressPrefix, escrowAddress("transfer", "channel-0"))
	if err != nil || addr != "nibi1a53udazy8ayufvy0s434pfwjcedzqv34pfxuza" {
		t.Fatalf("escrow address %s %v", addr, err)
	}
	if err := (denomTrace{Path: "transfer", BaseDenom: "uusdc"}).validate(); err == nil {
		t.Fatal("odd trace path accepted")
	}
}
