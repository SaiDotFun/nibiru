package testapp

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"time"

	tmdb "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
)

// HashChainID is the chain ID of every HashChain.
const HashChainID = "nibiru-hashchain-1"

// HashChainGenesisTime is the genesis time of every HashChain. Block h is at
// genesis time plus 5h seconds.
var HashChainGenesisTime = time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)

// HashChain is an in-process chain built only from fixed keys and times, so
// two builds of the app that keep state identical produce identical app
// hashes. Use it to compare the app hash of a branch with its base: run the
// same blocks on both and compare Hashes.
type HashChain struct {
	App *app.NibiruApp
	// Accounts are funded genesis accounts. Accounts[0] also delegates to
	// the single validator.
	Accounts []*secp256k1.PrivKey
	// Validator is the consensus key of the single bonded validator.
	Validator *ed25519.PrivKey
	// Hashes holds the app hash after each committed block, in hex.
	Hashes []string

	header tmproto.Header
	seqs   []uint64
	rng    *rand.Rand
}

// NewHashChain runs InitChain on a fresh in-memory app with numAccounts
// funded accounts and begins block 1.
func NewHashChain(numAccounts int) (*HashChain, error) {
	return NewHashChainWithDB(tmdb.NewMemDB(), sims.EmptyAppOptions{}, numAccounts)
}

// NewHashChainWithDB is NewHashChain on a caller-owned database and app
// options, so another binary can reopen the chain with ResumeHashChain.
func NewHashChainWithDB(
	db tmdb.DB, appOpts servertypes.AppOptions, numAccounts int,
) (*HashChain, error) {
	c := newHashChain(db, appOpts, numAccounts)
	stateBytes, err := json.Marshal(c.genesis())
	if err != nil {
		return nil, err
	}
	c.App.InitChain(abci.RequestInitChain{
		Time:            HashChainGenesisTime,
		ChainId:         HashChainID,
		ConsensusParams: sims.DefaultConsensusParams,
		AppStateBytes:   stateBytes,
	})
	c.beginBlock(1)
	return c, nil
}

// ResumeHashChain reopens a database that a HashChain with numAccounts
// accounts committed to, as a node restart does, and begins the next block.
// The app may come from a newer binary than the one that wrote the chain.
func ResumeHashChain(
	db tmdb.DB, appOpts servertypes.AppOptions, numAccounts int,
) *HashChain {
	c := newHashChain(db, appOpts, numAccounts)
	last := c.App.LastBlockHeight()
	ctx := c.App.NewUncachedContext(false, tmproto.Header{Height: last})
	for i := range c.Accounts {
		if acc := c.App.AccountKeeper.GetAccount(ctx, c.Addr(i)); acc != nil {
			c.seqs[i] = acc.GetSequence()
		}
	}
	c.beginBlock(last + 1)
	return c
}

func newHashChain(
	db tmdb.DB, appOpts servertypes.AppOptions, numAccounts int,
) *HashChain {
	c := &HashChain{
		App: app.NewNibiruApp(log.NewNopLogger(), db, nil, true, appOpts,
			baseapp.SetChainID(HashChainID)),
		Validator: ed25519.GenPrivKeyFromSecret([]byte("hashchain validator")),
		seqs:      make([]uint64, numAccounts),
		rng:       rand.New(rand.NewSource(1)),
	}
	for i := 0; i < numAccounts; i++ {
		c.Accounts = append(c.Accounts, secp256k1.GenPrivKeyFromSecret(
			[]byte(fmt.Sprintf("hashchain account %d", i))))
	}
	return c
}

// Addr returns the address of Accounts[i].
func (c *HashChain) Addr(i int) sdk.AccAddress {
	return sdk.AccAddress(c.Accounts[i].PubKey().Address())
}

// Ctx returns the context of the block in progress.
func (c *HashChain) Ctx() sdk.Context {
	return c.App.NewContext(false, c.header)
}

// Deliver signs msgs with Accounts[signer] and delivers them in the block in
// progress. It returns an error when the transaction fails.
func (c *HashChain) Deliver(signer int, msgs ...sdk.Msg) (abci.ExecTxResult, error) {
	acc := c.App.AccountKeeper.GetAccount(c.Ctx(), c.Addr(signer))
	if acc == nil {
		return abci.ExecTxResult{}, fmt.Errorf("account %d does not exist", signer)
	}
	txConfig := c.App.GetTxConfig()
	tx, err := sims.GenSignedMockTx(c.rng, txConfig, msgs,
		sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 5_000)), 1_000_000,
		HashChainID, []uint64{acc.GetAccountNumber()}, []uint64{c.seqs[signer]},
		c.Accounts[signer])
	if err != nil {
		return abci.ExecTxResult{}, err
	}
	txBz, err := txConfig.TxEncoder()(tx)
	if err != nil {
		return abci.ExecTxResult{}, err
	}
	res := c.App.DeliverTx(sdk.RequestDeliverTx{Tx: txBz})
	c.seqs[signer]++
	if res.Code != 0 {
		return res, fmt.Errorf("tx failed with code %d: %s", res.Code, res.Log)
	}
	return res, nil
}

// Commit ends and commits the block in progress, records its app hash, and
// begins the next block.
func (c *HashChain) Commit() string {
	c.App.EndBlock(sdk.RequestEndBlock{Height: c.header.Height})
	hash := hex.EncodeToString(c.App.Commit().Data)
	c.Hashes = append(c.Hashes, hash)
	c.beginBlock(c.header.Height + 1)
	return hash
}

func (c *HashChain) beginBlock(height int64) {
	c.header = tmproto.Header{
		ChainID:         HashChainID,
		Height:          height,
		Time:            HashChainGenesisTime.Add(time.Duration(height) * 5 * time.Second),
		ProposerAddress: c.Validator.PubKey().Address(),
	}
	c.App.BeginBlock(sdk.RequestBeginBlock{Header: c.header})
}

func (c *HashChain) genesis() app.GenesisState {
	cdc := c.App.AppCodec()
	gen := c.App.DefaultGenesis()
	gen[epochs.ModuleName] = cdc.MustMarshalJSON(
		epochs.DefaultGenesisFromTime(HashChainGenesisTime))
	gen[sudo.ModuleName] = cdc.MustMarshalJSON(&sudo.GenesisState{
		Sudoers: sudo.Sudoers{Root: testutil.ADDR_SUDO_ROOT},
	})

	coins := sdk.NewCoins(sdk.NewCoin(appconst.DENOM_UNIBI, sdkmath.NewInt(1e14)))
	bonded := sdk.NewCoins(sdk.NewCoin(appconst.DENOM_UNIBI, sdk.DefaultPowerReduction))
	var accounts []authtypes.GenesisAccount
	balances := []banktypes.Balance{{
		Address: authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String(),
		Coins:   bonded,
	}}
	supply := bonded
	for i, key := range c.Accounts {
		accounts = append(accounts,
			authtypes.NewBaseAccount(c.Addr(i), key.PubKey(), uint64(i), 0))
		balances = append(balances, banktypes.Balance{Address: c.Addr(i).String(), Coins: coins})
		supply = supply.Add(coins...)
	}
	gen[authtypes.ModuleName] = cdc.MustMarshalJSON(
		authtypes.NewGenesisState(authtypes.DefaultParams(), accounts))

	pkAny, err := codectypes.NewAnyWithValue(c.Validator.PubKey())
	if err != nil {
		panic(err)
	}
	valAddr := sdk.ValAddress(c.Validator.PubKey().Address())
	gen[stakingtypes.ModuleName] = cdc.MustMarshalJSON(stakingtypes.NewGenesisState(
		stakingtypes.DefaultParams(),
		[]stakingtypes.Validator{{
			OperatorAddress:   valAddr.String(),
			ConsensusPubkey:   pkAny,
			Status:            stakingtypes.Bonded,
			Tokens:            sdk.DefaultPowerReduction,
			DelegatorShares:   sdkmath.LegacyOneDec(),
			UnbondingTime:     time.Unix(0, 0).UTC(),
			Commission:        stakingtypes.NewCommission(sdkmath.LegacyZeroDec(), sdkmath.LegacyZeroDec(), sdkmath.LegacyZeroDec()),
			MinSelfDelegation: sdkmath.ZeroInt(),
		}},
		[]stakingtypes.Delegation{stakingtypes.NewDelegation(c.Addr(0), valAddr, sdkmath.LegacyOneDec())},
	))

	var bankGen banktypes.GenesisState
	cdc.MustUnmarshalJSON(gen[banktypes.ModuleName], &bankGen)
	bankGen.Balances = balances
	bankGen.Supply = supply
	gen[banktypes.ModuleName] = cdc.MustMarshalJSON(&bankGen)
	return gen
}
