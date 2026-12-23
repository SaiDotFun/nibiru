// Package parity records what the Go slashing, evidence and staking keepers do
// with a random history. The Rust tests replay the same history through the
// x-slashing contract and compare every block.
package parity

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/depinject"
	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	bfttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	cryptocodec "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/codec"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/runtime"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	simtestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	bankkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/keeper"
	banktestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/testutil"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence"
	evidencekeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/keeper"
	evidencetestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/testutil"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing"
	slashingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/keeper"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

const (
	golden         = "../testdata/parity.json"
	maxAgeBlocks   = 15
	maxAgeDuration = 30 * time.Second
	unbondingTime  = 60 * time.Second
	maxCandidates  = 60
)

type trace struct {
	Params     params   `json:"params"`
	Validators []string `json:"validators"` // consensus addresses, hex
	Operators  []string `json:"operators"`  // account addresses
	Blocks     []*block `json:"blocks"`
}

type params struct {
	Window int64  `json:"window"`
	Min    string `json:"min"`
	Jail   int64  `json:"jail"`
	Double string `json:"double"`
	Down   string `json:"down"`
}

type block struct {
	Height int64 `json:"height"`
	Time   int64 `json:"time"`
	// Status has one letter per validator before the block: x is missing,
	// u unbonded, j jailed, b both, and . anything else.
	Status   string       `json:"status"`
	Votes    [][3]int64   `json:"votes"`    // validator, power, signed
	Evidence [][4]int64   `json:"evidence"` // validator, height, time, power
	Slashes  []*slash     `json:"slashes"`
	Events   []string     `json:"events"`
	State    string       `json:"state"`  // digest after the block's votes
	Writes   [2]int       `json:"writes"` // records, bytes
	Txs      []*operation `json:"txs"`
}

type slash struct {
	Validator int    `json:"validator"`
	Height    int64  `json:"height"`
	Power     int64  `json:"power"`
	Fraction  string `json:"fraction"`
	Jail      bool   `json:"jail"`
	Burned    string `json:"burned"`
	Status    string `json:"status"` // after the slash and jail
	downtime  bool
}

// operation is one of the three ways state changes outside BeginBlock.
type operation struct {
	Bonded *int    `json:"bonded,omitempty"`
	Params *params `json:"params,omitempty"`
	Unjail *unjail `json:"unjail,omitempty"`
}

type unjail struct {
	Validator int     `json:"validator"`
	Jailed    bool    `json:"jailed"`
	Minimum   string  `json:"minimum"`
	Self      *string `json:"self"`
	Error     string  `json:"error"`
}

type validator struct {
	pub  *ed25519.PubKey
	cons sdk.ConsAddress
	oper sdk.ValAddress
	miss float64
}

// chain runs the real keepers. It embeds the staking keeper to record the
// calls slashing makes.
type chain struct {
	*stakingkeeper.Keeper
	t        *testing.T
	rng      *rand.Rand
	ctx      sdk.Context
	bank     bankkeeper.Keeper
	slashing slashingkeeper.Keeper
	evidence *evidencekeeper.Keeper
	msgs     stakingtypes.MsgServer
	stores   [2]storetypes.StoreKey
	vals     []*validator
	index    map[string]int
	block    *block
	sets     [2][][3]int64 // sets chosen at the last two block ends
	trace    trace
}

func (c *chain) SlashWithInfractionReason(ctx sdk.Context, addr sdk.ConsAddress, height, power int64, fraction sdk.Dec, reason stakingtypes.Infraction) sdkmath.Int {
	burned := c.Keeper.SlashWithInfractionReason(ctx, addr, height, power, fraction, reason)
	c.block.Slashes = append(c.block.Slashes, &slash{
		Validator: c.index[string(addr)], Height: height, Power: power,
		Fraction: fraction.String(), Burned: burned.String(), Status: c.status(ctx),
		downtime: reason == stakingtypes.Infraction_INFRACTION_DOWNTIME,
	})
	return burned
}

func (c *chain) Jail(ctx sdk.Context, addr sdk.ConsAddress) {
	c.Keeper.Jail(ctx, addr)
	last := c.block.Slashes[len(c.block.Slashes)-1]
	require.Equal(c.t, last.Validator, c.index[string(addr)])
	last.Jail, last.Status = true, c.status(ctx)
}

func (c *chain) status(ctx sdk.Context) string {
	var b strings.Builder
	for _, v := range c.vals {
		letter := byte('.')
		val, found := c.GetValidatorByConsAddr(ctx, v.cons)
		switch {
		case !found:
			letter = 'x'
		case val.IsJailed() && val.IsUnbonded():
			letter = 'b'
		case val.IsJailed():
			letter = 'j'
		case val.IsUnbonded():
			letter = 'u'
		}
		b.WriteByte(letter)
	}
	return b.String()
}

func newChain(t *testing.T, seed int64) *chain {
	config := sdk.GetConfig()
	config.SetBech32PrefixForAccount("nibi", "nibipub")
	config.SetBech32PrefixForConsensusNode("nibivalcons", "nibivalconspub")

	c := &chain{t: t, rng: rand.New(rand.NewSource(seed)), index: map[string]int{}}
	genesis := ed25519.GenPrivKeyFromSecret([]byte("genesis")).PubKey()
	startup := simtestutil.DefaultStartUpConfig()
	startup.ValidatorSet = func() (*bfttypes.ValidatorSet, error) {
		pub, err := cryptocodec.ToTmPubKeyInterface(genesis)
		return bfttypes.NewValidatorSet([]*bfttypes.Validator{bfttypes.NewValidator(pub, 1)}), err
	}
	var cdc codec.Codec
	var native slashingkeeper.Keeper
	var app *runtime.App
	app, err := simtestutil.SetupWithConfiguration(depinject.Configs(
		depinject.Supply(log.NewNopLogger()), evidencetestutil.AppConfig,
	), startup, &c.Keeper, &c.bank, &native, &cdc)
	require.NoError(t, err)

	keys := map[string]storetypes.StoreKey{}
	for _, key := range app.GetStoreKeys() {
		keys[key.Name()] = key
	}
	c.stores = [2]storetypes.StoreKey{keys[slashingtypes.StoreKey], keys[evidencetypes.StoreKey]}
	c.slashing = slashingkeeper.NewKeeper(cdc, nil, c.stores[0], c, "")
	c.evidence = evidencekeeper.NewKeeper(cdc, c.stores[1], c, c.slashing)
	c.msgs = stakingkeeper.NewMsgServerImpl(c.Keeper)

	c.ctx = app.NewContext(false, tmproto.Header{
		Height: 1, Time: time.Unix(1_790_000_000, 0).UTC(),
	}).WithConsensusParams(&tmproto.ConsensusParams{Evidence: &tmproto.EvidenceParams{
		MaxAgeNumBlocks: maxAgeBlocks, MaxAgeDuration: maxAgeDuration,
	}})
	staking := c.Keeper.GetParams(c.ctx)
	staking.UnbondingTime = unbondingTime
	staking.MaxValidators = 21
	staking.MaxEntries = 1_000
	require.NoError(t, c.Keeper.SetParams(c.ctx, staking))
	return c
}

func (c *chain) setParams(p slashingtypes.Params) params {
	require.NoError(c.t, c.slashing.SetParams(c.ctx, p))
	return params{
		p.SignedBlocksWindow, p.MinSignedPerWindow.String(), int64(p.DowntimeJailDuration),
		p.SlashFractionDoubleSign.String(), p.SlashFractionDowntime.String(),
	}
}

func (c *chain) coins(power int64) sdk.Coin {
	return sdk.NewCoin(c.BondDenom(c.ctx), sdk.NewInt(power*1_000_000+c.rng.Int63n(1_000_000)))
}

func (c *chain) createValidator(power int64) {
	pub := ed25519.GenPrivKeyFromSecret([]byte(fmt.Sprintf("validator %d", len(c.vals)))).PubKey().(*ed25519.PubKey)
	v := &validator{pub: pub, cons: sdk.ConsAddress(pub.Address())}
	account := sha256.Sum256(pub.Address())
	v.oper = account[:20]
	stake := c.coins(power)
	c.fund(sdk.AccAddress(v.oper), stake)
	msg, err := stakingtypes.NewMsgCreateValidator(v.oper, pub, stake,
		stakingtypes.Description{Moniker: "v"},
		stakingtypes.NewCommissionRates(sdk.ZeroDec(), sdk.ZeroDec(), sdk.ZeroDec()), sdk.OneInt())
	require.NoError(c.t, err)
	_, err = c.msgs.CreateValidator(c.ctx, msg)
	require.NoError(c.t, err)
	c.index[string(v.cons)] = len(c.vals)
	c.vals = append(c.vals, v)
	c.trace.Validators = append(c.trace.Validators, hex.EncodeToString(v.cons))
	c.trace.Operators = append(c.trace.Operators, sdk.AccAddress(v.oper).String())
}

func (c *chain) fund(to sdk.AccAddress, coin sdk.Coin) {
	require.NoError(c.t, banktestutil.FundAccount(c.bank, c.ctx, to, sdk.NewCoins(coin)))
}

// begin runs the keepers' BeginBlock hooks and records inputs and results.
func (c *chain) begin(votes [][3]int64, misbehavior [][4]int64) {
	c.ctx = c.ctx.WithBlockHeight(c.ctx.BlockHeight() + 1).
		WithBlockTime(c.ctx.BlockTime().Add(time.Second + time.Duration(c.rng.Int63n(int64(2*time.Second)))))
	c.block = &block{
		Height: c.ctx.BlockHeight(), Time: c.ctx.BlockTime().UnixNano(),
		Status: c.status(c.ctx), Votes: votes, Evidence: misbehavior,
		Slashes: []*slash{}, Events: []string{}, Txs: []*operation{},
	}
	c.trace.Blocks = append(c.trace.Blocks, c.block)

	var req sdk.RequestBeginBlock
	for _, vote := range votes {
		flag := tmproto.BlockIDFlagAbsent
		if vote[2] == 1 {
			flag = tmproto.BlockIDFlagCommit
			if c.rng.Intn(4) == 0 {
				flag = tmproto.BlockIDFlagNil
			}
		}
		req.LastCommitInfo.Votes = append(req.LastCommitInfo.Votes, abci.VoteInfo{
			Validator:   abci.Validator{Address: c.vals[vote[0]].cons, Power: vote[1]},
			BlockIdFlag: flag,
		})
	}
	for _, e := range misbehavior {
		req.ByzantineValidators = append(req.ByzantineValidators, abci.Misbehavior{
			Type:      abci.MisbehaviorType(1 + c.rng.Intn(2)),
			Validator: abci.Validator{Address: c.vals[e[0]].cons, Power: e[3]},
			Height:    e[1], Time: time.Unix(0, e[2]).UTC(),
		})
	}
	cache, commit := c.ctx.CacheContext()
	cache = cache.WithEventManager(sdk.NewEventManager())
	slashing.BeginBlocker(cache, req, c.slashing)
	evidence.BeginBlocker(cache, req, *c.evidence)
	for _, event := range cache.EventManager().Events() {
		if event.Type != slashingtypes.EventTypeSlash && event.Type != slashingtypes.EventTypeLiveness {
			continue
		}
		line := event.Type
		for _, attribute := range event.Attributes {
			line += " " + attribute.Key + "=" + attribute.Value
		}
		c.block.Events = append(c.block.Events, line)
	}
	c.countWrites(cache)
	commit()
	c.block.State = c.digest()
}

// countWrites compares the stores before and after the block. It counts each
// changed key once, with its new value, and each deleted key.
func (c *chain) countWrites(cache sdk.Context) {
	for _, key := range c.stores {
		before, after := c.ctx.KVStore(key), cache.KVStore(key)
		iter := after.Iterator(nil, nil)
		for ; iter.Valid(); iter.Next() {
			if !bytes.Equal(before.Get(iter.Key()), iter.Value()) {
				c.block.Writes[0]++
				c.block.Writes[1] += len(iter.Key()) + len(iter.Value())
			}
		}
		iter.Close()
		iter = before.Iterator(nil, nil)
		for ; iter.Valid(); iter.Next() {
			if !after.Has(iter.Key()) {
				c.block.Writes[0]++
				c.block.Writes[1] += len(iter.Key())
			}
		}
		iter.Close()
	}
}

// digest covers every signing record, every stored miss and every piece of
// evidence. The Rust test builds the same text.
func (c *chain) digest() string {
	var text strings.Builder
	store := c.ctx.KVStore(c.stores[0])
	for i, v := range c.vals {
		info, found := c.slashing.GetValidatorSigningInfo(c.ctx, v.cons)
		if !found {
			continue
		}
		slots := []int64{}
		iter := sdk.KVStorePrefixIterator(store, slashingtypes.ValidatorMissedBlockBitArrayPrefixKey(v.cons))
		for ; iter.Valid(); iter.Next() {
			key := iter.Key()
			slot := int64(binary.LittleEndian.Uint64(key[len(key)-8:]))
			if len(iter.Value()) > 0 { // a stored false encodes to no bytes
				slots = append(slots, slot)
			}
		}
		iter.Close()
		sort.Slice(slots, func(a, b int) bool { return slots[a] < slots[b] })
		fmt.Fprintf(&text, "%d %d %d %d.%d %t %d %v\n", i, info.StartHeight, info.IndexOffset,
			info.JailedUntil.Unix(), info.JailedUntil.Nanosecond(), info.Tombstoned,
			info.MissedBlocksCounter, slots)
	}
	iter := sdk.KVStorePrefixIterator(c.ctx.KVStore(c.stores[1]), evidencetypes.KeyPrefixEvidence)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		fmt.Fprintf(&text, "%x\n", iter.Key()[len(evidencetypes.KeyPrefixEvidence):])
	}
	sum := sha256.Sum256([]byte(text.String()))
	return hex.EncodeToString(sum[:8])
}

// end applies staking's validator changes, which start voting two blocks on.
func (c *chain) end() {
	staking.EndBlocker(c.ctx, c.Keeper)
	var set [][3]int64
	for i, v := range c.vals {
		info, found := c.slashing.GetValidatorSigningInfo(c.ctx, v.cons)
		if found && info.StartHeight == c.ctx.BlockHeight() {
			bonded := i
			c.block.Txs = append(c.block.Txs, &operation{Bonded: &bonded})
		}
		if power := c.GetLastValidatorPower(c.ctx, v.oper); power > 0 {
			set = append(set, [3]int64{int64(i), power, 1})
		}
	}
	c.sets[0], c.sets[1] = c.sets[1], set
}

func (c *chain) unjail(i int) {
	v := c.vals[i]
	val, found := c.GetValidator(c.ctx, v.oper)
	if !found {
		return
	}
	attempt := &unjail{Validator: i, Jailed: val.IsJailed(), Minimum: val.MinSelfDelegation.String()}
	if self, ok := c.GetDelegation(c.ctx, sdk.AccAddress(v.oper), v.oper); ok {
		tokens := val.TokensFromShares(self.Shares).TruncateInt().String()
		attempt.Self = &tokens
	}
	if err := c.slashing.Unjail(c.ctx, v.oper); err != nil {
		attempt.Error = err.Error()
	}
	c.block.Txs = append(c.block.Txs, &operation{Unjail: attempt})
}

// exposeOther moves operator b's stake out of a, then sets b's minimum so that
// slashing a for an earlier height also jails b.
func (c *chain) exposeOther(a, b int) bool {
	from, found := c.GetValidator(c.ctx, c.vals[a].oper)
	to, ok := c.GetValidator(c.ctx, c.vals[b].oper)
	if !found || !ok || a == b || from.IsJailed() || to.IsJailed() || !from.IsBonded() || !to.IsBonded() {
		return false
	}
	operator, stake := sdk.AccAddress(to.GetOperator()), c.coins(20)
	c.fund(operator, stake)
	if _, err := c.msgs.Delegate(c.ctx, stakingtypes.NewMsgDelegate(operator, from.GetOperator(), stake)); err != nil {
		return false
	}
	move := sdk.NewCoin(stake.Denom, stake.Amount.QuoRaw(2))
	if _, err := c.msgs.BeginRedelegate(c.ctx, stakingtypes.NewMsgBeginRedelegate(operator, from.GetOperator(), to.GetOperator(), move)); err != nil {
		return false
	}
	to, _ = c.GetValidator(c.ctx, to.GetOperator())
	self, ok := c.GetDelegation(c.ctx, operator, to.GetOperator())
	if !ok {
		return false
	}
	to.MinSelfDelegation = to.TokensFromShares(self.Shares).TruncateInt()
	c.SetValidator(c.ctx, to)
	return true
}

// randomHistory covers misses, window changes, jailing, unjailing, double
// signs, validators joining and leaving, and slashes that jail a second one.
// It also returns how many downtime slashes jailed another validator.
func randomHistory(t *testing.T, seed int64, blocks int) (trace, int) {
	c := newChain(t, seed)
	windows := []int64{10, 24, 24, 40, 300, 520}
	randomParams := func() slashingtypes.Params {
		return slashingtypes.NewParams(windows[c.rng.Intn(len(windows))],
			sdk.NewDecWithPrec(c.rng.Int63n(1001), 3), time.Duration(1+c.rng.Int63n(40))*time.Second,
			sdk.NewDecWithPrec(c.rng.Int63n(200), 3), sdk.NewDecWithPrec(1+c.rng.Int63n(100), 4))
	}
	c.trace.Params = c.setParams(randomParams())
	for i := 0; i < 24; i++ {
		c.createValidator(5 + c.rng.Int63n(200))
	}
	// Height 1 has no votes. Its end bonds the first validators.
	c.begin([][3]int64{}, [][4]int64{})
	c.end()

	otherJailed, stale := 0, 0
	for len(c.trace.Blocks) < blocks {
		votes := append([][3]int64{}, c.sets[0]...)
		c.rng.Shuffle(len(votes), func(i, j int) { votes[i], votes[j] = votes[j], votes[i] })
		for i := range votes {
			v := c.vals[votes[i][0]]
			if c.rng.Intn(60) == 0 {
				v.miss = []float64{0, 0, 0.05, 0.3, 0.6, 1}[c.rng.Intn(6)]
			}
			if c.rng.Float64() < v.miss {
				votes[i][2] = 0
			}
		}
		misbehavior := [][4]int64{}
		for c.rng.Intn(25) == 0 {
			i := c.rng.Intn(len(c.vals))
			if !c.slashing.HasValidatorSigningInfo(c.ctx, c.vals[i].cons) {
				continue
			}
			age := c.rng.Int63n(20)
			misbehavior = append(misbehavior, [4]int64{
				int64(i), c.ctx.BlockHeight() - age, c.ctx.BlockTime().UnixNano() - 2*age*int64(time.Second),
				1 + c.rng.Int63n(200),
			})
		}
		before := c.status(c.ctx)
		c.begin(votes, misbehavior)
		for _, s := range c.block.Slashes {
			for i := range s.Status {
				if i != s.Validator && s.Status[i] == 'j' && before[i] == '.' {
					otherJailed++
					if s.downtime {
						stale++
					}
				}
			}
			before = s.Status
		}

		for i := range c.vals {
			if (c.block.Status[i] == 'j' || c.block.Status[i] == 'b') && c.rng.Intn(12) == 0 || c.rng.Intn(400) == 0 {
				c.unjail(i)
			}
		}
		if c.rng.Intn(80) == 0 {
			next := c.setParams(randomParams())
			c.block.Txs = append(c.block.Txs, &operation{Params: &next})
		}
		if len(c.vals) < maxCandidates && c.rng.Intn(25) == 0 {
			c.createValidator(5 + c.rng.Int63n(200))
		}
		// Expose a validator close to a downtime penalty, and any other one.
		worst := -1
		var most int64
		for i, v := range c.vals {
			info, found := c.slashing.GetValidatorSigningInfo(c.ctx, v.cons)
			if found && info.MissedBlocksCounter > most {
				worst, most = i, info.MissedBlocksCounter
			}
		}
		if worst >= 0 && c.rng.Intn(3) == 0 {
			c.exposeOther(worst, c.rng.Intn(len(c.vals)))
		}
		if c.rng.Intn(10) == 0 {
			c.exposeOther(c.rng.Intn(len(c.vals)), c.rng.Intn(len(c.vals)))
		}
		if i := c.rng.Intn(len(c.vals)); c.rng.Intn(12) == 0 {
			// An operator withdraws part or all of its own stake.
			v := c.vals[i]
			val, found := c.GetValidator(c.ctx, v.oper)
			self, ok := c.GetDelegation(c.ctx, sdk.AccAddress(v.oper), v.oper)
			if found && ok && val.Tokens.IsPositive() {
				amount := val.TokensFromShares(self.Shares).TruncateInt()
				if c.rng.Intn(2) == 0 {
					amount = amount.QuoRaw(2)
				}
				if amount.IsPositive() {
					cache, commit := c.ctx.CacheContext()
					if _, err := c.msgs.Undelegate(cache, stakingtypes.NewMsgUndelegate(
						sdk.AccAddress(v.oper), v.oper, sdk.NewCoin(c.BondDenom(c.ctx), amount))); err == nil {
						commit()
					}
				}
			}
		}
		c.end()
	}
	downtime, double := 0, 0
	for _, b := range c.trace.Blocks {
		for _, s := range b.Slashes {
			if s.downtime {
				downtime++
			} else {
				double++
			}
		}
	}
	t.Logf("seed %d: %d blocks, %d validators, %d downtime slashes, %d double signs, %d other validators jailed, %d during votes",
		seed, blocks, len(c.vals), downtime, double, otherJailed, stale)
	require.Positive(t, downtime)
	require.Positive(t, double)
	return c.trace, stale
}

// steadyHistory is 21 validators on the mainnet params with fixed miss rates.
func steadyHistory(t *testing.T, window int64, blocks int, miss func(validator int) float64) trace {
	c := newChain(t, 7)
	p := slashingtypes.NewParams(window, sdk.NewDecWithPrec(5, 1), 600*time.Second,
		sdk.NewDecWithPrec(5, 2), sdk.NewDecWithPrec(1, 4))
	c.trace.Params = c.setParams(p)
	for i := 0; i < 21; i++ {
		c.createValidator(100)
	}
	c.begin([][3]int64{}, [][4]int64{})
	c.end()
	for len(c.trace.Blocks) < blocks {
		votes := append([][3]int64{}, c.sets[0]...)
		for i := range votes {
			if c.rng.Float64() < miss(int(votes[i][0])) {
				votes[i][2] = 0
			}
		}
		c.begin(votes, [][4]int64{})
		c.end()
	}
	return c.trace
}

func encode(t *testing.T, value trace) []byte {
	// One block per line keeps diffs of the recorded file readable.
	blocks := value.Blocks
	value.Blocks = nil
	head, err := json.Marshal(value)
	require.NoError(t, err)
	var out bytes.Buffer
	out.Write(bytes.TrimSuffix(head, []byte("null}")))
	for i, b := range blocks {
		line, err := json.Marshal(b)
		require.NoError(t, err)
		out.WriteString(map[bool]string{true: "[\n", false: ",\n"}[i == 0])
		out.Write(line)
	}
	out.WriteString("\n]}\n")
	return out.Bytes()
}

// TestRecordedHistory fails when the Go keepers no longer produce the history
// that the Rust tests replay. Set UPDATE_PARITY=1 to record it again.
func TestRecordedHistory(t *testing.T) {
	history, otherJailed := randomHistory(t, 1, 400)
	require.Positive(t, otherJailed)
	got := encode(t, history)
	if os.Getenv("UPDATE_PARITY") != "" {
		require.NoError(t, os.WriteFile(golden, got, 0o644))
	}
	want, err := os.ReadFile(golden)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, got), "%s is out of date", golden)
}

// TestWriteHistories writes longer histories and the storage measurements to
// X_SLASHING_TRACES for the ignored Rust tests.
func TestWriteHistories(t *testing.T) {
	dir := os.Getenv("X_SLASHING_TRACES")
	if dir == "" {
		t.Skip("X_SLASHING_TRACES is not set")
	}
	write := func(name string, value trace) {
		require.NoError(t, os.WriteFile(dir+"/"+name+".json", encode(t, value), 0o644))
	}
	for seed := int64(2); seed <= 7; seed++ {
		history, _ := randomHistory(t, seed, 1500)
		write(fmt.Sprintf("random-%d", seed), history)
	}
	write("steady-all-signed", steadyHistory(t, 35_000, 600, func(int) float64 { return 0 }))
	write("steady-1pct-misses", steadyHistory(t, 300, 1200, func(int) float64 { return 0.01 }))
	write("steady-one-offline", steadyHistory(t, 35_000, 600, func(v int) float64 {
		if v == 0 {
			return 1
		}
		return 0
	}))
}
