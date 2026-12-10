package evmstate_test

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethparams "github.com/ethereum/go-ethereum/params"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NibiruChain/nibiru/v2/app/wasmext"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
)

type blockingSimulationStore struct {
	storetypes.MultiStore
	beforeCache func()
}

func (s blockingSimulationStore) CacheMultiStore() storetypes.CacheMultiStore {
	s.beforeCache()
	return s.MultiStore.CacheMultiStore()
}

func (s *Suite) TestCallAndEstimateShareAdmission() {
	for _, tc := range []struct {
		name       string
		blockProbe int
	}{
		{"call_blocks_estimate", 0},
		{"estimate_blocks_call_until_second_probe_exits", 2},
	} {
		s.Run(tc.name, func() {
			deps := evmtest.NewTestDeps()
			state, keeper := deps.Ctx(), deps.App.EvmKeeper
			keeper.ConfigureEthCallQueries(100_000, 0, 1)
			to := common.HexToAddress("0x123456")
			args, err := json.Marshal(evm.JsonTxArgs{To: &to})
			s.Require().NoError(err)
			req := &evm.EthCallRequest{Args: args, GasCap: 100_000}

			testCtx, stop := context.WithTimeout(s.T().Context(), 10*time.Second)
			defer stop()
			workerCtx, cancel := context.WithCancel(testCtx)
			defer cancel()
			entered, resume := make(chan struct{}), make(chan struct{})
			resumeWorker := sync.OnceFunc(func() { close(resume) })
			defer resumeWorker()
			block := func() {
				close(entered)
				<-resume
			}
			var blocked sdk.Context
			if tc.blockProbe == 0 {
				blocked = state.WithMultiStore(ethCallBlockingStore{MultiStore: state.MultiStore(), blockOnce: sync.OnceFunc(block)})
			} else {
				probe := 0
				blocked = state.WithMultiStore(blockingSimulationStore{
					MultiStore: state.MultiStore(),
					beforeCache: func() {
						probe++
						if probe == tc.blockProbe {
							block()
						}
					},
				})
			}
			done := make(chan error, 1)
			go func() {
				public := sdk.WrapExternalQueryContext(workerCtx, blocked)
				var err error
				if tc.blockProbe == 0 {
					_, err = keeper.EthCall(public, req)
				} else {
					_, err = keeper.EstimateGas(public, req)
				}
				done <- err
			}()
			select {
			case <-entered:
			case err := <-done:
				s.T().Fatalf("simulation exited before reaching the gate: %v", err)
			case <-testCtx.Done():
				s.T().Fatal("simulation did not reach the gate")
			}

			cancel()
			public := sdk.WrapExternalQueryContext(testCtx, state)
			_, err = keeper.EthCall(public, req)
			s.True(sdkerrors.IsQueryCapacityError(err), "%v", err)
			_, err = keeper.EstimateGas(public, req)
			s.True(sdkerrors.IsQueryCapacityError(err), "%v", err)
			_, err = keeper.EstimateGas(public, &evm.EthCallRequest{GasCap: req.GasCap, Args: []byte("{")})
			s.Equal(codes.InvalidArgument, status.Code(err))

			query := wasmkeeper.AcceptListStargateQuerier(wasmext.WasmAcceptedStargateQueries(), deps.App.GRPCQueryRouter(), deps.App.AppCodec())
			data, err := req.Marshal()
			s.Require().NoError(err)
			raw, err := query(state.WithContext(workerCtx), &wvm.StargateQuery{Path: "/eth.evm.v1.Query/EstimateGas", Data: data})
			s.Require().NoError(err)
			var internal evm.EstimateGasResponse
			s.Require().NoError(deps.App.AppCodec().UnmarshalJSON(raw, &internal))
			s.GreaterOrEqual(internal.Gas, uint64(gethparams.TxGas))

			resumeWorker()
			select {
			case err := <-done:
				s.Equal(codes.Canceled, status.Code(err))
			case <-testCtx.Done():
				s.T().Fatal("canceled simulation did not return")
			}
			estimate, err := keeper.EstimateGas(public, req)
			s.Require().NoError(err)
			s.Equal(internal.Gas, estimate.Gas)
			call, err := keeper.EthCall(public, req)
			s.Require().NoError(err)
			s.Empty(call.VmError)
		})
	}
}

func (s *Suite) TestEstimateGasPreservesRevertAndGasAllowance() {
	deps := evmtest.NewTestDeps()
	state, keeper := deps.Ctx(), deps.App.EvmKeeper
	keeper.ConfigureEthCallQueries(100_000, time.Second, 1)
	public := sdk.WrapExternalQueryContext(s.T().Context(), state)
	for _, tc := range []struct {
		name, wantError string
		input           hexutil.Bytes
		cap             uint64
	}{
		{"constructor_revert", "estimate gas VMError: execution reverted", hexutil.Bytes{0x5f, 0x5f, 0xfd}, 100_000},
		{"insufficient_gas_allowance", "gas required exceeds allowance (21000)", hexutil.Bytes{0x00}, gethparams.TxGas},
	} {
		s.Run(tc.name, func() {
			args, err := json.Marshal(evm.JsonTxArgs{Input: &tc.input})
			s.Require().NoError(err)
			req := &evm.EthCallRequest{Args: args, GasCap: tc.cap}
			_, err = keeper.EstimateGas(state, req)
			s.Require().EqualError(err, tc.wantError)
			_, err = keeper.EstimateGas(public, req)
			s.Require().EqualError(err, tc.wantError)
		})
	}
}

func (s *Suite) TestEstimateGasHonorsOnlyCallerDeadline() {
	deps := evmtest.NewTestDeps()
	state, keeper := deps.Ctx(), deps.App.EvmKeeper
	keeper.ConfigureEthCallQueries(100_000, time.Nanosecond, 1)
	req := &evm.EthCallRequest{Args: []byte(`{"to":"0x0000000000000000000000000000000000123456"}`), GasCap: 100_000}
	estimate, err := keeper.EstimateGas(sdk.WrapExternalQueryContext(s.T().Context(), state), req)
	s.Require().NoError(err)
	s.GreaterOrEqual(estimate.Gas, uint64(gethparams.TxGas))

	expired, cancel := context.WithDeadline(s.T().Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = keeper.EstimateGas(sdk.WrapExternalQueryContext(expired, state), req)
	s.Equal(codes.DeadlineExceeded, status.Code(err))
}
