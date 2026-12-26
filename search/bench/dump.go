package main

import (
	"bufio"
	"encoding/json"
	"io"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// octets marshals as an array of numbers, the form serde uses for byte arrays.
type octets []byte

func (o octets) MarshalJSON() ([]byte, error) {
	numbers := make([]uint16, len(o))
	for i, b := range o {
		numbers[i] = uint16(b)
	}
	return json.Marshal(numbers)
}

type attributeRecord struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	Index bool   `json:"index"`
}

type eventRecord struct {
	Kind       string            `json:"kind"`
	Attributes []attributeRecord `json:"attributes"`
}

type txRecord struct {
	Index     int           `json:"index"`
	Hash      octets        `json:"hash"`
	Bytes     octets        `json:"bytes"`
	Code      uint32        `json:"code"`
	Codespace string        `json:"codespace"`
	Data      octets        `json:"data"`
	Log       string        `json:"log"`
	Info      string        `json:"info"`
	GasWanted int64         `json:"gas_wanted"`
	GasUsed   int64         `json:"gas_used"`
	Events    []eventRecord `json:"events"`
}

// blockRecord is BlockRecord in search/crates/types.
type blockRecord struct {
	ChainID     string        `json:"chain_id"`
	Height      int64         `json:"height"`
	Time        int64         `json:"time_unix_nanos"`
	Hash        octets        `json:"hash"`
	ParentHash  octets        `json:"parent_hash"`
	Txs         []txRecord    `json:"txs"`
	BlockEvents []eventRecord `json:"block_events"`
}

func eventRecords(events []abci.Event) []eventRecord {
	records := make([]eventRecord, len(events))
	for i, e := range events {
		records[i] = eventRecord{Kind: e.Type, Attributes: make([]attributeRecord, len(e.Attributes))}
		for j, a := range e.Attributes {
			records[i].Attributes[j] = attributeRecord{a.Key, a.Value, a.Index}
		}
	}
	return records
}

func newBlockRecord(block *types.Block, id types.BlockID, response *abci.ResponseFinalizeBlock) blockRecord {
	parent := make(octets, 32) // the first block has no parent
	copy(parent, block.LastBlockID.Hash)
	record := blockRecord{
		ChainID: block.ChainID, Height: block.Height, Time: block.Time.UnixNano(),
		Hash: octets(id.Hash), ParentHash: parent,
		Txs: make([]txRecord, len(block.Txs)), BlockEvents: eventRecords(response.Events),
	}
	for i, tx := range block.Txs {
		r := response.TxResults[i]
		record.Txs[i] = txRecord{
			Index: i, Hash: tx.Hash(), Bytes: octets(tx), Code: r.Code, Codespace: r.Codespace,
			Data: r.Data, Log: r.Log, Info: r.Info, GasWanted: r.GasWanted, GasUsed: r.GasUsed,
			Events: eventRecords(r.Events),
		}
	}
	return record
}

// Dump writes every indexed block as one line of JSON.
func (n *Node) Dump(w io.Writer) error {
	out := bufio.NewWriterSize(w, 1<<20)
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	for height := int64(1); height <= n.Indexed(); height++ {
		response, err := n.states.LoadFinalizeBlockResponse(height)
		if err != nil {
			return err
		}
		meta := n.blocks.LoadBlockMeta(height)
		if err := encoder.Encode(newBlockRecord(n.blocks.LoadBlock(height), meta.BlockID, response)); err != nil {
			return err
		}
	}
	return out.Flush()
}
