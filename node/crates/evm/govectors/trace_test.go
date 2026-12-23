package govectors

import (
	"encoding/json"
	"math/rand"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmstate"
)

// traceConfigs are the options that each message is traced with, in the order
// that trace_test.rs uses.
var traceConfigs = []evm.TraceConfig{
	{},
	{TracerConfig: &evm.TracerConfig{OnlyTopCall: true}},
	{Tracer: evm.TracerStruct},
	{Tracer: evm.TracerStruct, EnableMemory: true, EnableReturnData: true, DisableStack: true},
	{Tracer: evm.TracerStruct, DisableStorage: true, Limit: 7},
}

// trace runs the message as debug_traceTransaction does and keeps nothing of
// it. A long trace is recorded as its hash, unless the run is a large one. A
// message is not compared if Go puts a path of its own source into an answer.
func (r *runner) trace(msg core.Message, large bool) (out []string) {
	hasPath := false
	for _, config := range traceConfigs {
		var options json.RawMessage
		if config.TracerConfig != nil {
			options, _ = json.Marshal(config.TracerConfig)
		}
		ctx, _ := r.ctx.CacheContext()
		result, _, err := r.deps.EvmKeeper.TraceEthTxMsg(ctx, r.cfg, evmstate.TxConfig{}, msg, &config, options)
		text := ""
		if err != nil {
			text = "error: " + err.Error()
		} else {
			// Go's JSON escapes these three, which changes no value.
			text = strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").Replace(string(*result))
		}
		hasPath = hasPath || strings.Contains(text, ".go:") || strings.Contains(text, "2e676f3a")
		if !large && len(text) > 600 {
			text = hexutil.Encode(crypto.Keccak256([]byte(text)))
		}
		out = append(out, text)
	}
	if hasPath {
		return nil
	}
	return out
}

// TestTraces traces the messages of the other files. Each entry belongs to the
// message at the same place there.
func TestTraces(t *testing.T) {
	large := os.Getenv("VECTOR_DIR") != ""
	record := func(name string, run func(*runner)) [][]string {
		r, out := newRunner(t), [][]string{}
		r.before = func(msg core.Message) { out = append(out, r.trace(msg, large)) }
		run(r)
		if large {
			r.save(os.Getenv("VECTOR_DIR") + "/" + name + ".json")
		}
		// The first messages set up the state and are not in the file.
		return out[len(out)-len(r.out.Txs):]
	}
	seeded := func(name string, seed int64, small int, run func(*runner, *rand.Rand, int)) func(*runner) {
		return func(r *runner) {
			rng, count, _, _ := seeded(name, seed, small)
			r.randomHeader(rng)
			run(r, rng, count)
		}
	}
	files := map[string][][]string{
		"scenarios":       record("scenarios", scenarios),
		"opcodes":         record("opcodes", opcodes),
		"random":          record("random", seeded("random", 1, 120, randomPrograms)),
		"random_funtoken": record("random_funtoken", seeded("random_funtoken", 21, 80, randomFunToken)),
	}
	if large {
		save(t, os.Getenv("VECTOR_DIR")+"/traces.json", files)
		return
	}
	saveOrCompare(t, "../testdata/traces.json", files)
}
