package evmstate_test

import (
	"math/big"
	"testing"

	tmdb "github.com/cometbft/cometbft-db"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// A node configured with evm.tracer=access_list must execute both contract
// creation (msg.To == nil) and ordinary contract calls (msg.To != nil) without
// panicking, while running the tracer's opcode hooks.
func TestAccessListTracerCreateAndCall(t *testing.T) {
	chain, err := testapp.NewHashChainWithDB(
		tmdb.NewMemDB(),
		sims.AppOptionsMap{
			flags.FlagHome:   t.TempDir(),
			server.EVMTracer: evm.TracerAccessList,
		},
		1,
	)
	require.NoError(t, err)

	ctx := chain.Ctx()
	k := chain.App.EvmKeeper
	from := gethcommon.BytesToAddress(chain.Addr(0).Bytes())

	// Runtime (11 bytes): PUSH1 0x00, SLOAD, PUSH1 0x00, MSTORE, PUSH1 0x20, PUSH1 0x00, RETURN
	// Initcode: PUSH1 0x2a, PUSH1 0x00, SSTORE, PUSH11 <runtime>, PUSH1 0x00, MSTORE, PUSH1 0x0b, PUSH1 0x15, RETURN
	runtimeCode := gethcommon.FromHex("60005460005260206000f3")
	initCode := gethcommon.FromHex("602a6000556a60005460005260206000f3600052600b6015f3")

	createMsg := core.Message{
		From:      from,
		To:        nil,
		Nonce:     0,
		Value:     big.NewInt(0),
		GasLimit:  200_000,
		GasPrice:  big.NewInt(0),
		GasFeeCap: big.NewInt(0),
		GasTipCap: big.NewInt(0),
		Data:      initCode,
	}
	createSDB := k.NewSDB(ctx, k.TxConfig(ctx, gethcommon.Hash{1}))
	createEVM := k.NewEVM(ctx, createMsg, k.GetEVMConfig(ctx), nil, createSDB)
	createResp, err := k.ApplyEvmMsg(createMsg, createEVM, true)
	require.NoError(t, err)
	require.Empty(t, createResp.VmError)

	contractAddr := crypto.CreateAddress(from, 0)
	acc := k.GetAccount(ctx, contractAddr)
	require.NotNil(t, acc)
	require.Equal(t, runtimeCode, k.GetCode(ctx, gethcommon.BytesToHash(acc.CodeHash)))

	callMsg := core.Message{
		From:      from,
		To:        &contractAddr,
		Nonce:     1,
		Value:     big.NewInt(0),
		GasLimit:  200_000,
		GasPrice:  big.NewInt(0),
		GasFeeCap: big.NewInt(0),
		GasTipCap: big.NewInt(0),
	}
	callSDB := k.NewSDB(ctx, k.TxConfig(ctx, gethcommon.Hash{2}))
	callEVM := k.NewEVM(ctx, callMsg, k.GetEVMConfig(ctx), nil, callSDB)
	callResp, err := k.ApplyEvmMsg(callMsg, callEVM, true)
	require.NoError(t, err)
	require.Empty(t, callResp.VmError)
	require.Equal(t, gethcommon.BigToHash(big.NewInt(0x2a)).Bytes(), callResp.Ret)
}
