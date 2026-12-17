// Command history-replay compares two nodes' execution results with canonical headers.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	rpchttp "github.com/NibiruChain/nibiru/v2/bft/rpc/client/http"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	bfttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/contrib/wasmbench"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	channeltypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/04-channel/types"
)

type node struct {
	process
	rpc *rpchttp.HTTP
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
	ProcessID          int                        `json:"pid"`
	ExecutableSHA      string                     `json:"executable_sha256"`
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

type process struct {
	Compiler      string `json:"compiler"`
	LibrarySHA    string `json:"lib_sha256"`
	ExecutableSHA string `json:"executable_sha256"`
	PID           int    `json:"pid"`
	URL           string `json:"rpc"`
}

type session struct {
	LogDir       string    `json:"log_dir"`
	Chain        string    `json:"chain_id"`
	Machine      string    `json:"machine"`
	Arch         string    `json:"arch"`
	Commit       string    `json:"nibiru_commit"`
	Reference    string    `json:"reference"`
	Baseline     int64     `json:"baseline_height"`
	BaselineHash string    `json:"baseline_app_hash"`
	Deadline     time.Time `json:"deadline"`
	Nodes        []process `json:"nodes"`
}

//go:embed launch.py
var launcher string

const pythonBootstrap = `import sys, types
artifact = types.ModuleType("compiler_artifact")
exec(sys.argv.pop(1), artifact.__dict__)
sys.modules["compiler_artifact"] = artifact
exec(sys.argv.pop(1))
`

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) (err error) {
	cmd := exec.Command("python3", append([]string{"-I", "-c", pythonBootstrap, wasmbench.CompilerArtifactSource, launcher}, args...)...)
	cmd.Stderr = os.Stderr
	control, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	evidence, err := cmd.StdoutPipe()
	if err != nil {
		control.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		control.Close()
		return err
	}
	stopSignal := context.AfterFunc(ctx, func() { _ = cmd.Process.Signal(syscall.SIGTERM) })
	defer stopSignal()
	defer func() {
		control.Close()
		err = errors.Join(err, cmd.Wait())
	}()

	var s session
	if err := json.NewDecoder(evidence).Decode(&s); err != nil {
		if errors.Is(err, io.EOF) && (slices.Contains(args, "--help") || slices.Contains(args, "-h")) {
			// argparse sends usage to stderr so stdout is reserved for evidence.
			return nil
		}
		return fmt.Errorf("read verified replay session: %w", err)
	}
	out, err := os.OpenFile(filepath.Join(s.LogDir, "replay.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	return compareSession(ctx, out, s, cmd.Process.Pid)
}

func compareSession(ctx context.Context, out io.Writer, s session, launcherPID int) error {
	if len(s.Nodes) != 2 || s.Nodes[0].PID == s.Nodes[1].PID || s.Nodes[0].URL == s.Nodes[1].URL ||
		s.Nodes[0].Compiler != "singlepass" || s.Nodes[1].Compiler != "cranelift" ||
		s.Nodes[0].ExecutableSHA != s.Nodes[1].ExecutableSHA || s.Nodes[0].LibrarySHA == s.Nodes[1].LibrarySHA ||
		s.Baseline < 1 || s.BaselineHash == "" || s.Reference == "" || !s.Deadline.After(time.Now()) {
		return errors.New("invalid verified replay session")
	}
	for _, n := range s.Nodes {
		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", n.PID))
		if err != nil || !bytes.Contains(status, []byte(fmt.Sprintf("\nPPid:\t%d\n", launcherPID))) {
			return fmt.Errorf("%s process is not owned by the replay launcher", n.Compiler)
		}
	}
	canonical, err := rpchttp.NewWithTimeout(s.Reference, "/websocket", 15)
	if err != nil {
		return err
	}
	var nodes []node
	for _, proc := range s.Nodes {
		client, err := rpchttp.NewWithTimeout(proc.URL, "/websocket", 15)
		if err != nil {
			return err
		}
		nodes = append(nodes, node{proc, client})
	}

	common := record{Schema: "cl/v1", Lane: "c1", Machine: s.Machine, Arch: s.Arch, Commit: s.Commit, Chain: s.Chain}
	enc := json.NewEncoder(out)
	var overlap *bfttypes.BlockMeta
	for first := s.Baseline + 1; time.Now().Before(s.Deadline); {
		if err := ctx.Err(); err != nil {
			return err
		}
		tip, err := retryRPC(func() (*ctypes.ResultStatus, error) { return canonical.Status(ctx) })
		if err != nil {
			return err
		}
		end := tip.SyncInfo.LatestBlockHeight - 1
		for _, n := range nodes {
			info, err := n.rpc.ABCIInfo(ctx)
			if err != nil {
				return err
			}
			end = min(end, info.Response.LastBlockHeight)
		}
		if time.Now().After(s.Deadline) {
			return nil
		}
		if end < first {
			time.Sleep(min(3*time.Second, time.Until(s.Deadline)))
			continue
		}
		// /blockchain returns at most 20 headers, including the successor.
		end = min(end, first+18)
		metas, err := retryRPC(func() (*ctypes.ResultBlockchainInfo, error) {
			return canonical.BlockchainInfo(ctx, first, end+1)
		})
		if err != nil {
			return fmt.Errorf("reference heights %d through %d: %w", first, end+1, err)
		}
		headers, err := verifiedHeaders(metas.BlockMetas, s.Chain, first, end+1, overlap)
		if err != nil {
			return err
		}
		if overlap == nil && !strings.EqualFold(fmt.Sprintf("%X", headers[first].Header.AppHash), s.BaselineHash) {
			return errors.New("shared starting app hash differs from the canonical header")
		}
		for h := first; h <= end; h++ {
			if err := compare(ctx, enc, common, nodes, headers[h], headers[h+1]); err != nil {
				return fmt.Errorf("height %d: %w", h, err)
			}
		}
		first, overlap = end+1, headers[end+1]
	}
	return nil
}

func retryRPC[T any](read func() (T, error)) (T, error) {
	value, err := read()
	for delay := time.Second; err != nil && delay <= 4*time.Second; delay *= 2 {
		time.Sleep(delay)
		value, err = read()
	}
	return value, err
}

// These checks tie fields to the operator's block IDs. They do not verify a
// validator commit or establish that the operator follows the intended chain.
func verifiedHeaders(metas []*bfttypes.BlockMeta, chain string, first, last int64, overlap *bfttypes.BlockMeta) (map[int64]*bfttypes.BlockMeta, error) {
	headers := make(map[int64]*bfttypes.BlockMeta, len(metas))
	for _, meta := range metas {
		if meta == nil || meta.Header.ChainID != chain {
			return nil, errors.New("reference returned a missing header or a different chain")
		}
		h := meta.Header.Height
		if h < first || h > last || headers[h] != nil || len(meta.BlockID.Hash) == 0 ||
			!bytes.Equal(meta.Header.Hash(), meta.BlockID.Hash) {
			return nil, fmt.Errorf("invalid reference header or block ID at height %d", h)
		}
		headers[h] = meta
	}
	for h := first; h <= last; h++ {
		if headers[h] == nil || (h > first && !headers[h].Header.LastBlockID.Equals(headers[h-1].BlockID)) {
			return nil, fmt.Errorf("reference headers are missing or unlinked at height %d", h)
		}
	}
	if overlap != nil && !headers[first].BlockID.Equals(overlap.BlockID) {
		return nil, fmt.Errorf("reference changed across batches at height %d", first)
	}
	return headers, nil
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
			return fmt.Errorf("%s block results: %w", n.Compiler, err)
		}
		// Results are keyed by height. The local header identifies the block
		// that produced those results, including on a mismatching fork.
		header, err := n.rpc.Header(ctx, &h)
		if err != nil {
			return fmt.Errorf("%s header: %w", n.Compiler, err)
		}
		if header.Header == nil || !bytes.Equal(header.Header.Hash(), current.BlockID.Hash) ||
			result.Height != h || len(result.TxsResults) != len(block.Block.Txs) {
			return fmt.Errorf("%s returned a different block or incomplete results", n.Compiler)
		}
		for _, txResult := range result.TxsResults {
			if txResult == nil {
				return fmt.Errorf("%s returned a missing transaction result", n.Compiler)
			}
		}

		hash := bfttypes.NewResults(result.TxsResults).Hash()
		r := common
		r.Compiler, r.Digest, r.Height = n.Compiler, n.LibrarySHA, h
		r.ProcessID, r.ExecutableSHA = n.PID, n.ExecutableSHA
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
		switch msg.TypeUrl {
		case "/ibc.core.channel.v1.MsgAcknowledgement":
			var ack channeltypes.MsgAcknowledgement
			if ack.Unmarshal(msg.Value) == nil && strings.HasPrefix(ack.Packet.SourcePort, "wasm.") {
				return true
			}
		case "/ibc.core.channel.v1.MsgRecvPacket":
			var recv channeltypes.MsgRecvPacket
			if recv.Unmarshal(msg.Value) == nil && strings.HasPrefix(recv.Packet.DestinationPort, "wasm.") {
				return true
			}
		case "/ibc.core.channel.v1.MsgTimeout":
			var timeout channeltypes.MsgTimeout
			if timeout.Unmarshal(msg.Value) == nil && strings.HasPrefix(timeout.Packet.SourcePort, "wasm.") {
				return true
			}
		case "/ibc.core.channel.v1.MsgTimeoutOnClose":
			var timeout channeltypes.MsgTimeoutOnClose
			if timeout.Unmarshal(msg.Value) == nil && strings.HasPrefix(timeout.Packet.SourcePort, "wasm.") {
				return true
			}
		case "/cosmos.authz.v1beta1.MsgExec":
			var exec authz.MsgExec
			if exec.Unmarshal(msg.Value) == nil && containsWasm(exec.Msgs) {
				return true
			}
		}
	}
	return false
}
