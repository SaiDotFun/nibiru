// Package xcontracttest checks a contract port of a Go module against the
// module itself. It runs the same random sequence of messages and blocks on
// two chains built from the same genesis, one that keeps the Go module and one
// that activates the contract, and compares balances, module state, returned
// data, events and errors after every step. On a difference it shrinks the
// sequence and reports the first difference of the shortest sequence found.
package xcontracttest

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	tmdb "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
)

// GenesisTime is the genesis time of both chains. Epochs start here.
var GenesisTime = time.Unix(1_800_000_000, 0).UTC()

// Step is one transaction message or, when Msg is nil, the end of the current
// block and the start of the next one Advance later.
type Step struct {
	Msg     sdk.Msg
	Advance time.Duration
}

func (s Step) String() string {
	if s.Msg == nil {
		return fmt.Sprintf("block +%s", s.Advance)
	}
	data, err := app.MakeEncodingConfig().Codec.MarshalInterfaceJSON(s.Msg)
	if err != nil {
		return fmt.Sprintf("%T %v", s.Msg, s.Msg)
	}
	return string(data)
}

// Module plugs one Go module and its contract port into the harness.
type Module struct {
	Name string
	// Setup seeds both chains in the genesis block, before activation.
	// Optional.
	Setup func(chain *app.NibiruApp, ctx sdk.Context) error
	// Activate switches the contract chain to the contract in the genesis
	// block.
	Activate func(chain *app.NibiruApp, ctx sdk.Context) error
	// Project reads the module's state in a form both chains share, such as
	// its exported genesis and query responses.
	Project func(chain *app.NibiruApp, ctx sdk.Context) any
	// Draw returns one random step.
	Draw func(r *rand.Rand) Step
	// Simplify returns simpler variants of a step, tried while shrinking.
	// Optional.
	Simplify func(Step) []Step
	// Events drops events that only one implementation emits, applied to
	// both chains. Optional.
	Events func([]abci.Event) []abci.Event
	// Router returns the message router to use in place of the app's, for a
	// module whose wiring is not in the app yet. Optional.
	Router func(chain *app.NibiruApp) *baseapp.MsgServiceRouter
}

// Config sets how many random sequences to try and how long they are.
type Config struct {
	Seed  int64
	Runs  int
	Steps int
	// Shrinks caps the replays spent shrinking. Zero means 200.
	Shrinks int
}

// Mismatch is the first difference found, after shrinking.
type Mismatch struct {
	Module   string
	Seed     int64
	Steps    []Step
	Index    int   // step after which the chains differ; -1 is activation
	Height   int64 // block height of the Go chain after that step
	Field    string
	Go       string
	Contract string
}

func (m *Mismatch) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: Go module and contract differ (seed %d, %d steps)\n",
		m.Module, m.Seed, len(m.Steps))
	for i, s := range m.Steps {
		fmt.Fprintf(&b, "  %d: %s\n", i, s)
	}
	where := fmt.Sprintf("step %d", m.Index)
	if m.Index < 0 {
		where = "activation"
	}
	fmt.Fprintf(&b, "first difference after %s (height %d), in %s\n", where, m.Height, m.Field)
	if m.Field == "error" {
		fmt.Fprintf(&b, "  go:       %s\n  contract: %s\n", m.Go, m.Contract)
		return b.String()
	}
	for _, line := range onlyIn(m.Go, m.Contract) {
		fmt.Fprintf(&b, "  go only:       %s\n", line)
	}
	for _, line := range onlyIn(m.Contract, m.Go) {
		fmt.Fprintf(&b, "  contract only: %s\n", line)
	}
	return b.String()
}

// Check fails the test with the first difference between the module and its
// contract.
func Check(t testing.TB, m Module, cfg Config) {
	t.Helper()
	if mismatch := Run(t, m, cfg); mismatch != nil {
		t.Fatal(mismatch)
	}
}

// Run returns the first difference between the module and its contract after
// shrinking, or nil when every sequence agrees.
func Run(t testing.TB, m Module, cfg Config) *Mismatch {
	t.Helper()
	genesis := newGenesis()
	r := rand.New(rand.NewSource(cfg.Seed))
	for run := 0; run < cfg.Runs; run++ {
		steps := make([]Step, cfg.Steps)
		for i := range steps {
			steps[i] = m.Draw(r)
		}
		if mismatch := replay(t, m, genesis, steps); mismatch != nil {
			mismatch.Seed = cfg.Seed
			return shrink(t, m, genesis, mismatch, cfg.Shrinks)
		}
	}
	return nil
}

func shrink(t testing.TB, m Module, genesis []byte, found *Mismatch, budget int) *Mismatch {
	if budget == 0 {
		budget = 200
	}
	best := found
	best.Steps = best.Steps[:best.Index+1]
	try := func(steps []Step) bool {
		if budget == 0 {
			return false
		}
		budget--
		mismatch := replay(t, m, genesis, steps)
		if mismatch == nil {
			return false
		}
		mismatch.Seed = best.Seed
		mismatch.Steps = steps[:mismatch.Index+1]
		best = mismatch
		return true
	}
	for progress := true; progress && budget > 0; {
		progress = false
		for i := 0; i < len(best.Steps); i++ {
			candidate := append(append([]Step{}, best.Steps[:i]...), best.Steps[i+1:]...)
			if try(candidate) {
				progress = true
				i--
			}
		}
		if m.Simplify == nil {
			continue
		}
		for i := 0; i < len(best.Steps); i++ {
			for _, simpler := range m.Simplify(best.Steps[i]) {
				candidate := append([]Step{}, best.Steps...)
				candidate[i] = simpler
				if try(candidate) {
					progress = true
					break
				}
			}
		}
	}
	return best
}

// replay runs steps on a fresh pair of chains and returns the first
// difference.
func replay(t testing.TB, m Module, genesis []byte, steps []Step) *Mismatch {
	t.Helper()
	native, contract := newChain(t, genesis), newChain(t, genesis)
	for _, c := range []*chain{native, contract} {
		if m.Setup != nil {
			if err := m.Setup(c.app, c.ctx); err != nil {
				t.Fatalf("%s setup: %v", m.Name, err)
			}
		}
		c.router = c.app.MsgServiceRouter()
		if m.Router != nil {
			c.router = m.Router(c.app)
		}
	}
	if err := m.Activate(contract.app, contract.ctx); err != nil {
		t.Fatalf("%s activation: %v", m.Name, err)
	}
	native.nextBlock(time.Second)
	contract.nextBlock(time.Second)
	if mismatch := compare(m, native, contract, outcome{}, outcome{}); mismatch != nil {
		mismatch.Index, mismatch.Height = -1, native.ctx.BlockHeight()
		mismatch.Steps = steps[:0]
		return mismatch
	}
	for i, step := range steps {
		got, want := contract.run(step), native.run(step)
		if mismatch := compare(m, native, contract, want, got); mismatch != nil {
			mismatch.Index, mismatch.Height = i, native.ctx.BlockHeight()
			mismatch.Steps = steps
			return mismatch
		}
	}
	return nil
}

type outcome struct {
	data   []byte
	events []abci.Event
	err    error
}

func compare(m Module, native, contract *chain, want, got outcome) *Mismatch {
	events := func(list []abci.Event) string {
		if m.Events != nil {
			list = m.Events(list)
		}
		return renderEvents(list)
	}
	errText := func(err error) string {
		if err == nil {
			return "ok"
		}
		return "error: " + err.Error()
	}
	fields := []struct {
		name     string
		go_, ctr func() string
		equal    func(a, b string) bool
	}{
		// Error text comes from different code, so only success must match.
		{"error", func() string { return errText(want.err) }, func() string { return errText(got.err) },
			func(a, b string) bool { return (a == "ok") == (b == "ok") }},
		{"data", func() string { return hex.EncodeToString(want.data) }, func() string { return hex.EncodeToString(got.data) }, nil},
		{"events", func() string { return events(want.events) }, func() string { return events(got.events) }, nil},
		{"balances", native.balances, contract.balances, nil},
		{"state", func() string { return render(m.Project(native.app, native.ctx)) },
			func() string { return render(m.Project(contract.app, contract.ctx)) }, nil},
	}
	for _, f := range fields {
		a, b := f.go_(), f.ctr()
		if f.equal == nil && a == b || f.equal != nil && f.equal(a, b) {
			continue
		}
		return &Mismatch{Module: m.Name, Field: f.name, Go: a, Contract: b}
	}
	return nil
}

type chain struct {
	app    *app.NibiruApp
	ctx    sdk.Context
	router *baseapp.MsgServiceRouter
}

func newChain(t testing.TB, genesis []byte) *chain {
	t.Helper()
	nibiru := app.NewNibiruApp(log.NewNopLogger(), tmdb.NewMemDB(), nil, true, sims.EmptyAppOptions{})
	nibiru.InitChain(abci.RequestInitChain{
		Time:            GenesisTime,
		ConsensusParams: sims.DefaultConsensusParams,
		AppStateBytes:   genesis,
	})
	header := tmproto.Header{Height: 1, Time: GenesisTime}
	return &chain{app: nibiru, ctx: nibiru.NewContext(false, header)}
}

// run delivers a message the way a transaction does: stateless checks, then
// the message router on a cached store written back only on success.
func (c *chain) run(step Step) (out outcome) {
	if step.Msg == nil {
		return c.nextBlock(step.Advance)
	}
	if msg, ok := step.Msg.(interface{ ValidateBasic() error }); ok {
		if err := msg.ValidateBasic(); err != nil {
			return outcome{err: err}
		}
	}
	handler := c.router.Handler(step.Msg)
	if handler == nil {
		return outcome{err: fmt.Errorf("no route for %s", sdk.MsgTypeURL(step.Msg))}
	}
	cache, write := c.ctx.CacheContext()
	defer func() {
		if r := recover(); r != nil {
			out = outcome{err: fmt.Errorf("panic: %v", r)}
		}
	}()
	res, err := handler(cache, step.Msg)
	if err != nil {
		return outcome{err: err}
	}
	write()
	return outcome{data: res.Data, events: res.Events}
}

// nextBlock ends and commits the current block and begins the next one.
func (c *chain) nextBlock(advance time.Duration) outcome {
	end := c.app.EndBlock(sdk.RequestEndBlock{Height: c.ctx.BlockHeight()})
	c.app.Commit()
	header := tmproto.Header{Height: c.ctx.BlockHeight() + 1, Time: c.ctx.BlockTime().Add(advance)}
	begin := c.app.BeginBlock(sdk.RequestBeginBlock{Header: header})
	c.ctx = c.app.NewContext(false, header)
	return outcome{events: append(end.Events, begin.Events...)}
}

func (c *chain) balances() string {
	var lines []string
	c.app.BankKeeper.IterateAllBalances(c.ctx, func(addr sdk.AccAddress, coin sdk.Coin) bool {
		lines = append(lines, addr.String()+" "+coin.String())
		return false
	})
	c.app.BankKeeper.IterateTotalSupply(c.ctx, func(coin sdk.Coin) bool {
		lines = append(lines, "supply "+coin.String())
		return false
	})
	// The NIBI wei remainder sits outside bank balances. A remainder can exist
	// without unibi, so read it for every account.
	c.app.AccountKeeper.IterateAccounts(c.ctx, func(acc authtypes.AccountI) bool {
		if wei := c.app.BankKeeper.GetWeiBalance(c.ctx, acc.GetAddress()); !wei.IsZero() {
			lines = append(lines, acc.GetAddress().String()+" wei "+wei.Dec())
		}
		return false
	})
	lines = append(lines,
		"wei store "+c.app.BankKeeper.SumWeiStoreBals(c.ctx).String(),
		"wei block delta "+c.app.BankKeeper.WeiBlockDelta(c.ctx).String())
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func renderEvents(events []abci.Event) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString(e.Type)
		for _, a := range e.Attributes {
			fmt.Fprintf(&b, " %s=%s", a.Key, a.Value)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// render writes v as sorted "path = value" lines, so a difference names the
// field that differs.
func render(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%+v", v)
	}
	var tree any
	if err := json.Unmarshal(data, &tree); err != nil {
		return string(data)
	}
	var lines []string
	var walk func(path string, node any)
	walk = func(path string, node any) {
		switch node := node.(type) {
		case map[string]any:
			for k, child := range node {
				walk(path+"."+k, child)
			}
		case []any:
			for i, child := range node {
				walk(fmt.Sprintf("%s[%d]", path, i), child)
			}
		default:
			value, _ := json.Marshal(node)
			lines = append(lines, strings.TrimPrefix(path, ".")+" = "+string(value))
		}
	}
	walk("", tree)
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// onlyIn returns up to five lines of a that b lacks.
func onlyIn(a, b string) []string {
	seen := map[string]int{}
	for _, line := range strings.Split(b, "\n") {
		seen[line]++
	}
	var out []string
	for _, line := range strings.Split(a, "\n") {
		if seen[line] > 0 {
			seen[line]--
		} else if len(out) < 5 {
			out = append(out, line)
		}
	}
	return out
}

// newGenesis builds the shared genesis once: a single validator, the test
// sudo root and epochs starting at GenesisTime.
func newGenesis() []byte {
	nibiru := app.NewNibiruApp(log.NewNopLogger(), tmdb.NewMemDB(), nil, true, sims.EmptyAppOptions{})
	cdc := nibiru.AppCodec()
	gen := nibiru.DefaultGenesis()
	gen[epochs.ModuleName] = cdc.MustMarshalJSON(epochs.DefaultGenesisFromTime(GenesisTime))
	gen[sudo.ModuleName] = cdc.MustMarshalJSON(&sudo.GenesisState{Sudoers: sudo.Sudoers{
		Root:  testutil.ADDR_SUDO_ROOT,
		Roles: []sudo.RoleMembers{{Role: sudo.RoleWasmDeployer, Members: []string{testutil.ADDR_SUDO_ROOT}}},
	}})
	gen, err := testapp.GenesisStateWithSingleValidator(cdc, gen)
	if err != nil {
		panic(err)
	}
	data, err := json.Marshal(gen)
	if err != nil {
		panic(err)
	}
	return data
}
