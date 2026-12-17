// Command history-replay compares two nodes' execution results with canonical headers.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	rpchttp "github.com/NibiruChain/nibiru/v2/bft/rpc/client/http"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	bfttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
)

type node struct {
	name, digest string
	rpc          *rpchttp.HTTP
}

type coverage struct {
	Txs                 int      `json:"txs"`
	WasmTxs             int      `json:"wasm_txs"`
	FailedWasmTxs       int      `json:"failed_wasm_txs"`
	OutOfGasWasmTxs     int      `json:"out_of_gas_wasm_txs"`
	WasmOutOfGasLogTxs  int      `json:"wasm_out_of_gas_log_txs"`
	WasmTxsWithEvents   int      `json:"wasm_txs_with_events"`
	WasmMigrationEvents int      `json:"wasm_migration_events"`
	UndecodableTxBodies int      `json:"undecodable_tx_bodies"`
	WasmContracts       []string `json:"wasm_contracts,omitempty"`
}

type record struct {
	Schema             string                     `json:"schema"`
	Lane               string                     `json:"lane"`
	Machine            string                     `json:"machine"`
	Arch               string                     `json:"arch"`
	Commit             string                     `json:"nibiru_commit"`
	Digest             string                     `json:"lib_sha256"`
	Compiler           string                     `json:"compiler"`
	Chain              string                     `json:"chain_id"`
	Height             int64                      `json:"height"`
	BlockHash          string                     `json:"block_hash"`
	AppHash            string                     `json:"app_hash"`
	LastResultsHash    string                     `json:"last_results_hash"`
	ExpectedAppHash    string                     `json:"reference_app_hash"`
	ExpectedResultHash string                     `json:"reference_last_results_hash"`
	Match              bool                       `json:"match"`
	PeerResultsDiffer  bool                       `json:"peer_results_differ,omitempty"`
	Coverage           coverage                   `json:"coverage"`
	Difference         *ctypes.ResultBlockResults `json:"finalize_block_on_mismatch,omitempty"`
}

func main() {
	var first, last int64
	var common record
	var reference, singlepass, cranelift, singlepassSHA, craneliftSHA string
	flag.Int64Var(&first, "first", 0, "first executed block height")
	flag.Int64Var(&last, "last", 0, "last executed block height")
	flag.StringVar(&common.Chain, "chain-id", "cataclysm-1", "expected chain ID")
	flag.StringVar(&common.Machine, "machine", "homebox", "execution machine")
	flag.StringVar(&common.Arch, "arch", "x86_64", "execution architecture")
	flag.StringVar(&common.Commit, "commit", "", "source commit of both nodes")
	flag.StringVar(&reference, "reference", "", "canonical CometBFT RPC")
	flag.StringVar(&singlepass, "singlepass", "", "Singlepass node RPC")
	flag.StringVar(&cranelift, "cranelift", "", "Cranelift node RPC")
	flag.StringVar(&singlepassSHA, "singlepass-sha256", "", "mapped Singlepass library SHA-256")
	flag.StringVar(&craneliftSHA, "cranelift-sha256", "", "mapped Cranelift library SHA-256")
	flag.Parse()
	if first < 1 || last < first || last == math.MaxInt64 || len(common.Commit) != 40 ||
		len(singlepassSHA) != 64 || len(craneliftSHA) != 64 || singlepassSHA == craneliftSHA ||
		reference == "" || singlepass == "" || cranelift == "" || singlepass == cranelift ||
		reference == singlepass || reference == cranelift {
		flag.Usage()
		os.Exit(2)
	}

	common.Schema, common.Lane = "cl/v1", "c1"
	err := run(context.Background(), os.Stdout, common, first, last, reference, []nodeURL{
		{"singlepass", singlepassSHA, singlepass},
		{"cranelift", craneliftSHA, cranelift},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type nodeURL struct {
	name, digest, url string
}

func run(ctx context.Context, out io.Writer, common record, first, last int64, reference string, urls []nodeURL) error {
	canonical, err := rpchttp.NewWithTimeout(reference, "/websocket", 15)
	if err != nil {
		return err
	}
	var nodes []node
	for _, config := range urls {
		client, err := rpchttp.NewWithTimeout(config.url, "/websocket", 15)
		if err != nil {
			return err
		}
		nodes = append(nodes, node{config.name, config.digest, client})
	}

	enc := json.NewEncoder(out)
	// /blockchain returns at most 20 headers. Each batch needs one extra
	// header because execution at H is committed by the header at H+1.
	for start := first; start <= last; {
		end := start + min(18, last-start)
		metas, err := canonical.BlockchainInfo(ctx, start, end+1)
		if err != nil {
			return fmt.Errorf("reference heights %d through %d: %w", start, end+1, err)
		}
		headers := make(map[int64]*bfttypes.BlockMeta, len(metas.BlockMetas))
		for _, meta := range metas.BlockMetas {
			if meta == nil || meta.Header.ChainID != common.Chain {
				return errors.New("reference returned a missing header or a different chain")
			}
			headers[meta.Header.Height] = meta
		}
		for h := start; h <= end; h++ {
			current, next := headers[h], headers[h+1]
			if current == nil || next == nil || !next.Header.LastBlockID.Equals(current.BlockID) {
				return fmt.Errorf("reference does not contain linked headers for %d and %d", h, h+1)
			}
			if err := compare(ctx, enc, common, nodes, current, next); err != nil {
				return fmt.Errorf("height %d: %w", h, err)
			}
		}
		start = end + 1
	}
	return nil
}

func compare(ctx context.Context, enc *json.Encoder, common record, nodes []node, current, next *bfttypes.BlockMeta) error {
	h := current.Header.Height
	block, err := nodes[0].rpc.Block(ctx, &h)
	if err != nil {
		return err
	}
	if block.Block == nil || len(block.Block.Txs) != current.NumTxs ||
		!block.BlockID.Equals(current.BlockID) || !bytes.Equal(block.Block.Hash(), current.BlockID.Hash) ||
		!bytes.Equal(block.Block.Txs.Hash(), current.Header.DataHash) {
		return errors.New("Singlepass block does not match reference block ID or transaction data")
	}

	var records []record
	var results []*ctypes.ResultBlockResults
	var mismatch bool
	for _, n := range nodes {
		result, err := n.rpc.BlockResults(ctx, &h)
		if err != nil {
			return fmt.Errorf("%s block results: %w", n.name, err)
		}
		// Results are keyed by height. The local header identifies the block
		// that produced those results, including on a mismatching fork.
		header, err := n.rpc.Header(ctx, &h)
		if err != nil {
			return fmt.Errorf("%s header: %w", n.name, err)
		}
		if header.Header == nil || !bytes.Equal(header.Header.Hash(), current.BlockID.Hash) ||
			result.Height != h || len(result.TxsResults) != len(block.Block.Txs) {
			return fmt.Errorf("%s returned a different block or incomplete results", n.name)
		}
		for _, txResult := range result.TxsResults {
			if txResult == nil {
				return fmt.Errorf("%s returned a missing transaction result", n.name)
			}
		}

		hash := bfttypes.NewResults(result.TxsResults).Hash()
		r := common
		r.Compiler, r.Digest, r.Height = n.name, n.digest, h
		r.BlockHash = current.BlockID.Hash.String()
		r.AppHash = fmt.Sprintf("%X", result.AppHash)
		r.LastResultsHash = fmt.Sprintf("%X", hash)
		r.ExpectedAppHash = fmt.Sprintf("%X", next.Header.AppHash)
		r.ExpectedResultHash = fmt.Sprintf("%X", next.Header.LastResultsHash)
		r.Match = bytes.Equal(result.AppHash, next.Header.AppHash) && bytes.Equal(hash, next.Header.LastResultsHash)
		r.Coverage = countCoverage(block.Block.Txs, result)
		records, results = append(records, r), append(results, result)
		mismatch = mismatch || !r.Match
	}
	peerMismatch := !reflect.DeepEqual(results[0].TxsResults, results[1].TxsResults) ||
		!reflect.DeepEqual(results[0].FinalizeBlockEvents, results[1].FinalizeBlockEvents)
	for i, row := range records {
		if mismatch || peerMismatch {
			row.Difference = results[i]
		}
		row.PeerResultsDiffer = peerMismatch
		if err := enc.Encode(row); err != nil {
			return err
		}
	}
	if mismatch {
		return errors.New("execution diverged from the reference header")
	}
	if peerMismatch {
		return errors.New("execution produced different transaction results or block events between nodes")
	}
	return nil
}

func countCoverage(txs bfttypes.Txs, results *ctypes.ResultBlockResults) coverage {
	c := coverage{Txs: len(txs)}
	contracts := make(map[string]struct{})
	for i, raw := range txs {
		r := results.TxsResults[i]
		var envelope tx.TxRaw
		var body tx.TxBody
		decodeErr := envelope.Unmarshal(raw)
		if decodeErr == nil {
			decodeErr = body.Unmarshal(envelope.BodyBytes)
		}
		if decodeErr != nil {
			c.UndecodableTxBodies++
		}
		hasEvents := wasmEvents(r.Events, &c, contracts)
		wasm := containsWasm(body.Messages)
		if hasEvents {
			c.WasmTxsWithEvents++
		}
		if wasm || hasEvents {
			c.WasmTxs++
			if r.Code != 0 {
				c.FailedWasmTxs++
				if r.Codespace == sdkerrors.ErrOutOfGas.Codespace() && r.Code == sdkerrors.ErrOutOfGas.ABCICode() {
					c.OutOfGasWasmTxs++
				} else if strings.Contains(strings.ToLower(r.Log), "out of gas") {
					c.WasmOutOfGasLogTxs++
				}
			}
		}
	}
	wasmEvents(results.FinalizeBlockEvents, &c, contracts)
	c.WasmContracts = slices.Sorted(maps.Keys(contracts))
	return c
}

func wasmEvents(events []abci.Event, c *coverage, contracts map[string]struct{}) bool {
	found := false
	for _, event := range events {
		switch event.Type {
		case "migrate":
			c.WasmMigrationEvents++
			found = true
		case "wasm", "execute", "instantiate", "store_code", "sudo":
			found = true
		default:
			found = found || strings.HasPrefix(event.Type, "wasm-")
		}
		for _, attr := range event.Attributes {
			if attr.Key == "_contract_address" {
				contracts[attr.Value] = struct{}{}
				found = true
			}
		}
	}
	return found
}

func containsWasm(messages []*codectypes.Any) bool {
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		if strings.HasPrefix(msg.TypeUrl, "/cosmwasm.wasm.v1.") {
			return true
		}
		if msg.TypeUrl == "/cosmos.authz.v1beta1.MsgExec" {
			var exec authz.MsgExec
			if exec.Unmarshal(msg.Value) == nil && containsWasm(exec.Msgs) {
				return true
			}
		}
	}
	return false
}
