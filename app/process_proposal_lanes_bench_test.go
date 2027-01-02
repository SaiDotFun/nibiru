package app

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// mainnetMaxBlockBytes is the consensus parameter Block.MaxBytes on mainnet.
const mainnetMaxBlockBytes = 22_020_096

// fillBlock repeats txs until the block reaches [mainnetMaxBlockBytes].
func fillBlock(txs ...[]byte) (block [][]byte) {
	var size uint64
	for i := 0; ; i++ {
		tx := txs[i%len(txs)]
		size += proposalTxSize(tx)
		if size > mainnetMaxBlockBytes {
			return block
		}
		block = append(block, tx)
	}
}

// BenchmarkProposalLanes measures the lane work that lane rules add to a
// proposal of the largest size mainnet allows. "decode" is the part of "check"
// spent decoding, which the stock ProcessProposal handler does a second time.
// "order" is the proposer's ordering of an oracle lane of that size.
func BenchmarkProposalLanes(b *testing.B) {
	f := newClassifyFixture(b)
	config := MakeEncodingConfig().TxConfig
	encode := func(tx sdk.Tx) []byte {
		txBytes, err := config.TxEncoder()(tx)
		require.NoError(b, err)
		return txBytes
	}
	oracle := oracleLaneRule{saiOracle: f.oracle}
	call := encode(f.build(nil, f.exec(f.feeder, f.oracle, testSetPricesMsg)))
	earlier := encode(f.build(nil, f.exec(f.feeder, f.perp+"x", testExpiryMsg)))
	trade := encode(f.build(nil, f.exec(f.payer, f.perp, testExpiryMsg)))

	block := fillBlock(trade)
	b.Run(fmt.Sprintf("decode/%d txs", len(block)), func(b *testing.B) {
		for b.Loop() {
			for _, txBytes := range block {
				_, err := config.TxDecoder()(txBytes)
				require.NoError(b, err)
			}
		}
	})
	b.Run(fmt.Sprintf("check/%d txs", len(block)), func(b *testing.B) {
		for b.Loop() {
			require.NoError(b, checkProposalLanes(config.TxDecoder(), block,
				f.zeroGasActors, oracle, mainnetMaxBlockBytes))
		}
	})
	flood := splitNonEVMProposalTxs(config.TxDecoder(), fillBlock(earlier, call),
		f.zeroGasActors, oracle)[proposalLaneOracle]
	b.Run(fmt.Sprintf("order/%d txs", len(flood)), func(b *testing.B) {
		for b.Loop() {
			require.Len(b, orderOracleLane(flood), len(flood))
		}
	})
}
