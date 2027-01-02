package ibclegacy_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/ibclegacy"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/client"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/icatypes"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/transfer"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/std"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtx "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/tx"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	govv1beta1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1beta1"
)

type fixture struct {
	Action string `json:"action"`
	Height string `json:"height"`
	Hash   string `json:"hash"`
	Tx     string `json:"tx"`
}

func newRegistry() codectypes.InterfaceRegistry {
	registry := codectypes.NewInterfaceRegistry()
	std.RegisterInterfaces(registry)
	ibclegacy.RegisterInterfaces(registry)
	return registry
}

// TestMainnetTxsDecode decodes IBC transactions taken from Nibiru mainnet
// blocks and renders them as JSON, as the transaction queries do.
func TestMainnetTxsDecode(t *testing.T) {
	registry := newRegistry()
	cdc := codec.NewProtoCodec(registry)
	decode := authtx.DefaultTxDecoder(cdc)

	f, err := os.Open("testdata/mainnet_txs.jsonl")
	require.NoError(t, err)
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, 1<<20)
	n, updates := 0, 0
	for scanner.Scan() {
		var fx fixture
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &fx))
		t.Run(fx.Action, func(t *testing.T) {
			raw, err := base64.StdEncoding.DecodeString(fx.Tx)
			require.NoError(t, err)
			require.Equal(t, fx.Hash, fmt.Sprintf("%X", sha256.Sum256(raw)))

			tx, err := decode(raw)
			require.NoError(t, err, "height %s", fx.Height)

			found := false
			for _, msg := range tx.GetMsgs() {
				if sdk.MsgTypeURL(msg) == fx.Action {
					found = true
				}
				require.ErrorContains(t, msg.ValidateBasic(), "ibc is retired")
			}
			require.True(t, found, "no %s in tx", fx.Action)

			// Rendering resolves every nested Any, such as light client
			// headers inside MsgUpdateClient.
			txJSON, err := authtx.DefaultJSONTxEncoder(cdc)(tx)
			require.NoError(t, err)
			require.Contains(t, string(txJSON), fx.Action)
			require.NotContains(t, string(txJSON), "unable to resolve")
			if strings.Contains(string(txJSON), "MsgUpdateClient") {
				require.Contains(t, string(txJSON), "/ibc.lightclients.tendermint.v1.Header")
				updates++
			}
		})
		n++
	}
	require.NoError(t, scanner.Err())
	require.Equal(t, 7, n)
	require.Positive(t, updates, "no fixture carries a light client header")
}

func TestLegacyContentAndGrantDecode(t *testing.T) {
	registry := newRegistry()
	cdc := codec.NewProtoCodec(registry)

	content := &client.ClientUpdateProposal{
		Title: "t", SubjectClientId: "07-tendermint-1", SubstituteClientId: "07-tendermint-2",
	}
	anyContent, err := codectypes.NewAnyWithValue(content)
	require.NoError(t, err)
	bz, err := cdc.Marshal(anyContent)
	require.NoError(t, err)
	var gotAny codectypes.Any
	require.NoError(t, cdc.Unmarshal(bz, &gotAny))
	var got govv1beta1.Content
	require.NoError(t, cdc.UnpackAny(&gotAny, &got))
	require.Equal(t, "07-tendermint-2", got.(*client.ClientUpdateProposal).SubstituteClientId)
	require.Error(t, got.ValidateBasic())

	var grant authz.Authorization = &transfer.TransferAuthorization{}
	anyGrant, err := codectypes.NewAnyWithValue(grant)
	require.NoError(t, err)
	var gotGrant authz.Authorization
	require.NoError(t, cdc.UnpackAny(anyGrant, &gotGrant))
	_, err = gotGrant.Accept(sdk.Context{}, &transfer.MsgTransfer{})
	require.Error(t, err)
	require.True(t, strings.HasSuffix(gotGrant.MsgTypeURL(), "MsgTransfer"))
}

// TestInterchainAccountCodec covers the account store and genesis export.
// Decode fresh bytes for each interface so the Any cache cannot hide a
// missing registration.
func TestInterchainAccountCodec(t *testing.T) {
	cdc := codec.NewProtoCodec(newRegistry())
	addr := sdk.AccAddress([]byte("legacy-account-00001"))
	original := &icatypes.InterchainAccount{
		BaseAccount:  authtypes.NewBaseAccount(addr, nil, 17, 3),
		AccountOwner: "icacontroller-owner",
	}
	wire, err := cdc.MarshalInterface(original)
	require.NoError(t, err)
	require.Contains(t, string(wire), "/ibc.applications.interchain_accounts.v1.InterchainAccount")
	var account authtypes.AccountI
	require.NoError(t, cdc.UnmarshalInterface(wire, &account))
	require.Equal(t, addr, account.GetAddress())
	require.Equal(t, uint64(17), account.GetAccountNumber())
	require.Error(t, account.SetPubKey(nil))
	require.Error(t, account.SetSequence(4))
	require.Equal(t, uint64(3), account.GetSequence())

	var genesis authtypes.GenesisAccount
	require.NoError(t, cdc.UnmarshalInterface(wire, &genesis))
	require.NoError(t, genesis.Validate())
	require.Equal(t, original, genesis)
	exported, err := cdc.MarshalInterfaceJSON(genesis)
	require.NoError(t, err)
	var restored authtypes.GenesisAccount
	require.NoError(t, cdc.UnmarshalInterfaceJSON(exported, &restored))
	require.Equal(t, original, restored)
}
