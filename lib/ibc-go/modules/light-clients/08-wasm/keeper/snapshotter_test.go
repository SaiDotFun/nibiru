package keeper_test

import (
	"encoding/hex"
	"io"
	"time"

	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"

	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm/keeper"
	wasmtesting "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm/testing"
	"github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm/testing/simapp"
	"github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm/types"
)

func (suite *KeeperTestSuite) TestSnapshotter() {
	gzippedContract, err := types.GzipIt(wasmtesting.CreateMockContract([]byte("gzipped-contract")))
	suite.Require().NoError(err)

	testCases := []struct {
		name      string
		contracts [][]byte
	}{
		{
			name:      "single contract",
			contracts: [][]byte{wasmtesting.Code},
		},
		{
			name:      "multiple contracts",
			contracts: [][]byte{wasmtesting.Code, gzippedContract},
		},
	}

	for _, tc := range testCases {
		tc := tc

		suite.Run(tc.name, func() {
			t := suite.T()
			wasmClientApp := suite.SetupSnapshotterWithMockVM()

			ctx := wasmClientApp.NewUncachedContext(false, tmproto.Header{
				ChainID: "foo",
				Height:  wasmClientApp.LastBlockHeight() + 1,
				Time:    time.Now(),
			})

			var srcChecksumCodes []byte
			var checksums [][]byte
			// store contract on chain
			for _, contract := range tc.contracts {
				signer := authtypes.NewModuleAddress(govtypes.ModuleName).String()
				msg := types.NewMsgStoreCode(signer, contract)

				res, err := wasmClientApp.WasmClientKeeper.StoreCode(ctx, msg)
				suite.Require().NoError(err)

				checksums = append(checksums, res.Checksum)
				srcChecksumCodes = append(srcChecksumCodes, res.Checksum...)

				suite.Require().NoError(err)
			}

			// create snapshot
			res := wasmClientApp.Commit()
			suite.Require().NotNil(res)

			snapshotHeight := uint64(wasmClientApp.LastBlockHeight())
			snapshot, err := wasmClientApp.SnapshotManager().Create(snapshotHeight)
			suite.Require().NoError(err)
			suite.Require().NotNil(snapshot)

			// setup dest app with snapshot imported
			destWasmClientApp := simapp.SetupWithEmptyStore(t, suite.mockVM)
			destCtx := destWasmClientApp.NewUncachedContext(false, tmproto.Header{
				ChainID: "bar",
				Height:  destWasmClientApp.LastBlockHeight() + 1,
				Time:    time.Now(),
			})

			resp, err := destWasmClientApp.WasmClientKeeper.Checksums(destCtx, &types.QueryChecksumsRequest{})
			suite.Require().NoError(err)
			suite.Require().Empty(resp.Checksums)

			suite.Require().NoError(destWasmClientApp.SnapshotManager().Restore(*snapshot))

			for i := uint32(0); i < snapshot.Chunks; i++ {
				chunkBz, err := wasmClientApp.SnapshotManager().LoadChunk(snapshot.Height, snapshot.Format, i)
				suite.Require().NoError(err)

				end, err := destWasmClientApp.SnapshotManager().RestoreChunk(chunkBz)
				suite.Require().NoError(err)

				if end {
					break
				}
			}

			var allDestAppChecksumsInWasmVMStore []byte
			// check wasm contracts are imported
			ctx = destWasmClientApp.NewUncachedContext(false, tmproto.Header{
				ChainID: "foo",
				Height:  destWasmClientApp.LastBlockHeight() + 1,
				Time:    time.Now(),
			})

			for _, checksum := range checksums {
				resp, err := destWasmClientApp.WasmClientKeeper.Code(ctx, &types.QueryCodeRequest{Checksum: hex.EncodeToString(checksum)})
				suite.Require().NoError(err)

				checksum, err := types.CreateChecksum(resp.Data)
				suite.Require().NoError(err)

				allDestAppChecksumsInWasmVMStore = append(allDestAppChecksumsInWasmVMStore, checksum...)
			}

			suite.Require().Equal(srcChecksumCodes, allDestAppChecksumsInWasmVMStore)
		})
	}
}

func (suite *KeeperTestSuite) TestSnapshotterRequiresAllCodes() {
	app := suite.SetupSnapshotterWithMockVM()
	ctx := app.NewUncachedContext(false, tmproto.Header{Height: 1})
	s := keeper.NewWasmSnapshotter(ctx.MultiStore(), &app.WasmClientKeeper)
	restore := func(payloads ...[]byte) error {
		return s.RestoreExtension(1, keeper.SnapshotFormat, func() ([]byte, error) {
			if len(payloads) == 0 {
				return nil, io.EOF
			}
			payload := payloads[0]
			payloads = payloads[1:]
			return payload, nil
		})
	}
	suite.Require().NoError(restore())
	add := func(name string) []byte {
		code := wasmtesting.CreateMockContract([]byte(name))
		hash, err := types.CreateChecksum(code)
		suite.Require().NoError(err)
		suite.Require().NoError(types.AddChecksum(ctx, app.AppCodec(), app.GetKey(types.StoreKey), hash))
		payload, err := types.GzipIt(code)
		suite.Require().NoError(err)
		return payload
	}
	a, b := add("a"), add("b")
	suite.ErrorContains(restore(), "missing 2")
	suite.ErrorContains(restore(a), "missing 1")
	suite.ErrorContains(restore(a, a), "missing 1")
	suite.NoError(restore(b, a))
	unexpected, err := types.GzipIt(wasmtesting.CreateMockContract([]byte("unregistered")))
	suite.Require().NoError(err)
	suite.ErrorContains(restore(a, unexpected), "unexpected 08-wasm code")
	notWasm, err := types.GzipIt([]byte("not wasm"))
	suite.Require().NoError(err)
	for _, bad := range [][][]byte{
		{a}, {a, unexpected}, {[]byte("not gzip")}, {a[:len(a)-5]}, {notWasm},
	} {
		suite.ErrorIs(restore(bad...), snapshottypes.ErrInvalidSnapshot)
	}
}
