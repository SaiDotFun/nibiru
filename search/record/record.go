// Package record writes the block encoding of search/crates/codec.
package record

import (
	"encoding/binary"
	"unicode/utf8"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
)

// The vectors in search/export/testdata hold Go and Rust to the same bytes.

const (
	recordVersion = 1
	maxShared     = 128
)

type writer struct {
	out    []byte
	shared map[string]uint64
}

func newWriter() *writer {
	return &writer{out: []byte{recordVersion}, shared: map[string]uint64{}}
}

func (w *writer) uint(v uint64) { w.out = binary.AppendUvarint(w.out, v) }

func (w *writer) int(v int64) { w.out = binary.AppendVarint(w.out, v) }

func (w *writer) bytes(v []byte) {
	w.uint(uint64(len(v)))
	w.out = append(w.out, v...)
}

func (w *writer) hash(v []byte) {
	var hash [32]byte
	copy(hash[:], v)
	w.out = append(w.out, hash[:]...)
}

func (w *writer) string(s string) {
	if !utf8.ValidString(s) {
		// One U+FFFD for each invalid byte, as the node's JSON has it.
		s = string([]rune(s))
	}
	if n, ok := w.shared[s]; ok {
		w.uint(n<<1 | 1)
		return
	}
	if len(s) <= maxShared {
		w.shared[s] = uint64(len(w.shared))
	}
	w.uint(uint64(len(s)) << 1)
	w.out = append(w.out, s...)
}

func (w *writer) events(events []abci.Event) {
	w.uint(uint64(len(events)))
	for _, event := range events {
		w.string(event.Type)
		all := uint64(1)
		for _, a := range event.Attributes {
			if !a.Index {
				all = 0
			}
		}
		w.uint(uint64(len(event.Attributes))<<1 | all)
		for _, a := range event.Attributes {
			w.string(a.Key)
			w.string(a.Value)
			if all == 0 {
				if a.Index {
					w.out = append(w.out, 1)
				} else {
					w.out = append(w.out, 0)
				}
			}
		}
	}
}

// EncodeBlock returns the bytes that decode_block reads. The response must have
// one result for each transaction.
func EncodeBlock(block *cmttypes.Block, response *abci.ResponseFinalizeBlock) []byte {
	head := newWriter()
	head.hash(block.Hash())
	head.hash(block.LastBlockID.Hash)
	head.uint(uint64(block.Height))
	head.int(block.Time.UnixNano())
	head.string(block.ChainID)
	head.uint(uint64(len(block.Txs)))
	head.events(response.Events)

	out := newWriter()
	out.bytes(head.out)
	for i, tx := range block.Txs {
		out.bytes(encodeTx(i, tx, response.TxResults[i]))
	}
	return out.out
}

func encodeTx(index int, tx cmttypes.Tx, result *abci.ExecTxResult) []byte {
	w := newWriter()
	w.hash(tx.Hash())
	w.uint(uint64(index))
	w.uint(uint64(result.Code))
	w.int(result.GasWanted)
	w.int(result.GasUsed)
	w.bytes(tx)
	w.bytes(result.Data)
	w.string(result.Codespace)
	w.string(result.Log)
	w.string(result.Info)
	w.events(result.Events)
	return w.out
}
