package main

import (
	"encoding/json"
	"errors"
	"math/big"
	"math/rand"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/mempool"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

const (
	testChainID = "nibiru-localnet-0"
	tip         = int64(6)
	faultHeight = int64(4)
)

// recordChain commits blocks with bank transfers, a failing transfer and EVM
// contract deployments through the real block executor. It returns the
// databases a node would have left behind and the results of the last block.
func recordChain(t *testing.T) (Chain, *cmttypes.GenesisDoc, *abci.ResponseFinalizeBlock) {
	t.Helper()
	bankKey, ethAcc := secp256k1.GenPrivKey(), evmtest.NewEthPrivAcc()
	sender := sdk.AccAddress(bankKey.PubKey().Address())

	template, gen := testapp.NewNibiruTestApp(app.GenesisState{})
	cdc := template.AppCodec()
	var auth authtypes.GenesisState
	cdc.MustUnmarshalJSON(gen[authtypes.ModuleName], &auth)
	accounts, err := authtypes.UnpackAccounts(auth.Accounts)
	require.NoError(t, err)
	accounts = append(accounts, authtypes.NewBaseAccount(sender, bankKey.PubKey(), 1, 0))
	gen[authtypes.ModuleName] = cdc.MustMarshalJSON(
		authtypes.NewGenesisState(auth.Params, accounts))

	var bank banktypes.GenesisState
	cdc.MustUnmarshalJSON(gen[banktypes.ModuleName], &bank)
	coins := sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1e12))
	for _, addr := range []sdk.AccAddress{sender, ethAcc.NibiruAddr} {
		bank.Balances = append(bank.Balances, banktypes.Balance{Address: addr.String(), Coins: coins})
		bank.Supply = bank.Supply.Add(coins...)
	}
	gen[banktypes.ModuleName] = cdc.MustMarshalJSON(&bank)

	// A validator that is bonded in genesis has no signing info unless the
	// slashing genesis carries it.
	var staking stakingtypes.GenesisState
	cdc.MustUnmarshalJSON(gen[stakingtypes.ModuleName], &staking)
	require.NoError(t, staking.UnpackInterfaces(template.InterfaceRegistry()))
	slashing := slashingtypes.DefaultGenesisState()
	for _, val := range staking.Validators {
		cons, err := val.GetConsAddr()
		require.NoError(t, err)
		slashing.SigningInfos = append(slashing.SigningInfos, slashingtypes.SigningInfo{
			Address: cons.String(),
			ValidatorSigningInfo: slashingtypes.NewValidatorSigningInfo(
				cons, 0, 0, time.Unix(0, 0).UTC(), false, 0),
		})
	}
	gen[slashingtypes.ModuleName] = cdc.MustMarshalJSON(slashing)

	appState, err := json.Marshal(gen)
	require.NoError(t, err)

	genesis := &cmttypes.GenesisDoc{
		ChainID: testChainID, GenesisTime: time.Now().UTC(),
		ConsensusParams: cmttypes.DefaultConsensusParams(), AppState: appState,
	}
	require.NoError(t, genesis.ValidateAndComplete())

	side := openSide("source", t.TempDir(), testChainID, dbm.NewMemDB())
	res, err := InitChain(side, genesis)
	require.NoError(t, err)
	vals, err := cmttypes.PB2TM.ValidatorUpdates(res.Validators)
	require.NoError(t, err)

	state, err := sm.MakeGenesisState(genesis)
	require.NoError(t, err)
	state.Validators = cmttypes.NewValidatorSet(vals)
	state.NextValidators = cmttypes.NewValidatorSet(vals).CopyIncrementProposerPriority(1)
	state.AppHash = res.AppHash
	states := sm.NewStore(dbm.NewMemDB(), sm.StoreOptions{})
	require.NoError(t, states.Save(state))
	blocks := store.NewBlockStore(dbm.NewMemDB())

	conns := proxy.NewAppConns(
		proxy.NewLocalClientCreator(side.App.ABCIServer()), proxy.NopMetrics())
	require.NoError(t, conns.Start())
	t.Cleanup(func() { _ = conns.Stop() })
	executor := sm.NewBlockExecutor(states, log.NewNopLogger(), conns.Consensus(),
		&mempool.NopMempool{}, sm.EmptyEvidencePool{}, blocks)

	txConfig := side.App.GetTxConfig()
	send := func(sequence uint64, amount int64) cmttypes.Tx {
		msg := &banktypes.MsgSend{
			FromAddress: sender.String(), ToAddress: ethAcc.NibiruAddr.String(),
			Amount: sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, amount)),
		}
		tx, err := sims.GenSignedMockTx(rand.New(rand.NewSource(int64(sequence))), txConfig,
			[]sdk.Msg{msg}, sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1e6)),
			500_000, testChainID, []uint64{1}, []uint64{sequence}, bankKey)
		require.NoError(t, err)
		bz, err := txConfig.TxEncoder()(tx)
		require.NoError(t, err)
		return bz
	}
	ethChainID := appconst.GetEthChainID(testChainID)
	deploy := func(nonce uint64) cmttypes.Tx {
		key, err := ethAcc.PrivKey.ToECDSA()
		require.NoError(t, err)
		signed, err := gethcore.SignNewTx(key, gethcore.LatestSignerForChainID(ethChainID),
			&gethcore.LegacyTx{
				Nonce: nonce, Gas: 200_000, GasPrice: big.NewInt(1e12),
				// PUSH1 1, PUSH1 0, SSTORE, STOP
				Data: []byte{0x60, 1, 0x60, 0, 0x55, 0},
			})
		require.NoError(t, err)
		msg := new(evm.MsgEthereumTx)
		require.NoError(t, msg.FromEthereumTx(signed))
		tx, err := msg.BuildTx(txConfig.NewTxBuilder(), evm.EVMBankDenom)
		require.NoError(t, err)
		bz, err := txConfig.TxEncoder()(tx)
		require.NoError(t, err)
		return bz
	}

	lastCommit := &cmttypes.Commit{}
	for height := int64(1); height <= tip; height++ {
		sequence := uint64(height-1) * 2
		txs := []cmttypes.Tx{
			send(sequence, 5), send(sequence+1, 1e15), deploy(uint64(height - 1)),
		}
		block, err := state.MakeBlock(height, txs, lastCommit, nil,
			state.Validators.GetProposer().Address)
		require.NoError(t, err)
		parts, err := block.MakePartSet(cmttypes.BlockPartSizeBytes)
		require.NoError(t, err)
		id := cmttypes.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
		commit := &cmttypes.Commit{Height: height, BlockID: id}
		for _, val := range state.Validators.Validators {
			commit.Signatures = append(commit.Signatures, cmttypes.CommitSig{
				BlockIDFlag: cmttypes.BlockIDFlagCommit, ValidatorAddress: val.Address,
				Timestamp: block.Time.Add(time.Second), Signature: make([]byte, 64),
			})
		}
		blocks.SaveBlock(block, parts, commit)
		state, err = executor.ApplyVerifiedBlock(state, id, block)
		require.NoError(t, err)
		lastCommit = commit
	}
	last, err := states.LoadFinalizeBlockResponse(tip)
	require.NoError(t, err)
	return Chain{Blocks: blocks, States: states, Tip: state}, genesis, last
}

// faultyStore is a CommitMultiStore that misbehaves at faultHeight.
type faultyStore struct {
	*rootmulti.Store
	corrupt    func(*faultyStore)
	dropHeader bool
	lastBank   []byte
}

func (s *faultyStore) SetCommitHeader(h cmtproto.Header) {
	if !s.dropHeader || h.Height != faultHeight {
		s.Store.SetCommitHeader(h)
	}
}

func (s *faultyStore) WorkingHash() []byte {
	if s.corrupt != nil && s.LatestVersion() == faultHeight-1 {
		s.corrupt(s)
	}
	return s.Store.WorkingHash()
}

func (s *faultyStore) OnWrite(_ storetypes.StoreKey, key, _ []byte, deleted bool) error {
	if !deleted {
		s.lastBank = append([]byte{}, key...)
	}
	return nil
}

func (s *faultyStore) bank() storetypes.CommitKVStore {
	return s.GetCommitKVStore(s.StoreKeysByName()[banktypes.StoreKey])
}

func TestReplay(t *testing.T) {
	chain, genesis, last := recordChain(t)

	// The recorded chain must exercise success, failure and the EVM, or a
	// match would prove little.
	require.Len(t, last.TxResults, 3)
	require.Zero(t, last.TxResults[0].Code, last.TxResults[0].Log)
	require.NotZero(t, last.TxResults[1].Code)
	require.Zero(t, last.TxResults[2].Code, last.TxResults[2].Log)

	newReplay := func(t *testing.T, faulty *faultyStore) Replay {
		faulty.Store = rootmulti.NewStore(dbm.NewMemDB(), log.NewNopLogger())
		r := Replay{
			Chain: chain, Logger: log.NewNopLogger(),
			IAVL: openSide("iavl", t.TempDir(), testChainID, dbm.NewMemDB()),
			Shadow: openSide("shadow", t.TempDir(), testChainID, dbm.NewMemDB(),
				func(b *baseapp.BaseApp) { b.SetCMS(faulty) }),
		}
		faulty.AddListeners(faulty.StoreKeysByName()[banktypes.StoreKey],
			[]storetypes.WriteListener{faulty})
		for _, side := range []*Side{r.IAVL, r.Shadow} {
			_, err := InitChain(side, genesis)
			require.NoError(t, err)
		}
		return r
	}
	requireDivergence := func(t *testing.T, err error, height int64, where string) {
		t.Helper()
		var d *Divergence
		require.True(t, errors.As(err, &d), "want a divergence, got %v", err)
		require.Equal(t, height, d.Height)
		require.Contains(t, d.Where, where)
	}

	t.Run("same results on both sides", func(t *testing.T) {
		r := newReplay(t, &faultyStore{})
		r.SameHash = true
		require.NoError(t, r.Run(tip))
		require.Equal(t, tip, r.IAVL.App.LastBlockHeight())
		require.Equal(t, tip, r.Shadow.App.LastBlockHeight())
	})

	t.Run("flat store matches IAVL across a restart", func(t *testing.T) {
		iavlHome, flatHome, iavlDB := t.TempDir(), t.TempDir(), dbm.NewMemDB()
		for _, to := range []int64{3, tip} {
			flat, closeFlat, err := openFlat(flatHome, log.NewNopLogger())
			require.NoError(t, err)
			r := Replay{
				Chain: chain, Logger: log.NewNopLogger(), ScanEvery: 1,
				IAVL: openSide("iavl", iavlHome, testChainID, iavlDB),
				Shadow: openSide("flat", flatHome, testChainID, dbm.NewMemDB(),
					func(b *baseapp.BaseApp) { b.SetCMS(flat) }),
			}
			if to == 3 {
				for _, side := range []*Side{r.IAVL, r.Shadow} {
					_, err := InitChain(side, genesis)
					require.NoError(t, err)
				}
			}
			require.NoError(t, r.Run(to))
			require.Equal(t, to, r.Shadow.App.LastBlockHeight())
			require.NotEqual(t, r.IAVL.App.LastCommitID().Hash, r.Shadow.App.LastCommitID().Hash)
			require.NoError(t, closeFlat())
		}
	})

	t.Run("a side that is behind catches up", func(t *testing.T) {
		r := newReplay(t, &faultyStore{})
		for height := int64(1); height <= 3; height++ {
			require.NoError(t, r.step(height, true, false))
		}
		require.NoError(t, r.Run(5))
		require.Equal(t, int64(5), r.Shadow.App.LastBlockHeight())
		require.NoError(t, r.Run(tip))
	})

	t.Run("changed value of a written key", func(t *testing.T) {
		r := newReplay(t, &faultyStore{corrupt: func(s *faultyStore) {
			s.bank().Set(s.lastBank, append(s.bank().Get(s.lastBank), 1))
		}})
		requireDivergence(t, r.Run(tip), faultHeight, "store bank key")
	})

	t.Run("record that no write reported", func(t *testing.T) {
		r := newReplay(t, &faultyStore{corrupt: func(s *faultyStore) {
			s.bank().Set([]byte{0xff, 0xff}, []byte{1})
		}})
		requireDivergence(t, r.Run(tip), tip, "store bank key 0xffff")

		r = newReplay(t, &faultyStore{corrupt: func(s *faultyStore) {
			s.bank().Set([]byte{0xff, 0xff}, []byte{1})
		}})
		r.ScanEvery = 1
		requireDivergence(t, r.Run(tip), faultHeight, "store bank key 0xffff")
	})

	t.Run("lost commit header", func(t *testing.T) {
		r := newReplay(t, &faultyStore{dropHeader: true})
		requireDivergence(t, r.Run(tip), faultHeight, "commit time")
	})

	t.Run("IAVL app that does not match the chain", func(t *testing.T) {
		r := newReplay(t, &faultyStore{})
		r.Chain.Tip.AppHash = []byte("other")
		requireDivergence(t, r.Run(tip), tip, "recorded app hash")
	})

	t.Run("chain that switched to the flat store", func(t *testing.T) {
		// Both apps give IAVL hashes. Only the second one is compared with the
		// recorded hashes from the switch on.
		r := newReplay(t, &faultyStore{})
		r.FlatFrom = tip
		require.NoError(t, r.Run(tip))

		r = newReplay(t, &faultyStore{})
		r.FlatFrom = tip
		r.Chain.Tip.AppHash = []byte("other")
		requireDivergence(t, r.Run(tip), tip, "shadow and recorded app hash")
	})

	t.Run("target above the recording", func(t *testing.T) {
		require.ErrorContains(t, newReplay(t, &faultyStore{}).Run(tip+1), "above the recorded tip")
	})
}

func TestDiffResponses(t *testing.T) {
	response := func() *abci.ResponseFinalizeBlock {
		event := func(v string) []abci.Event {
			return []abci.Event{{Type: "e", Attributes: []abci.EventAttribute{{Key: "k", Value: v}}}}
		}
		return &abci.ResponseFinalizeBlock{
			AppHash: []byte{1}, Events: event("block"),
			TxResults: []*abci.ExecTxResult{{Data: []byte{1}, GasUsed: 10, GasWanted: 20, Events: event("tx")}},
		}
	}
	for where, change := range map[string]func(*abci.ResponseFinalizeBlock){
		"tx 0 code":              func(r *abci.ResponseFinalizeBlock) { r.TxResults[0].Code = 5 },
		"tx 0 gas used":          func(r *abci.ResponseFinalizeBlock) { r.TxResults[0].GasUsed++ },
		"tx 0 gas wanted":        func(r *abci.ResponseFinalizeBlock) { r.TxResults[0].GasWanted++ },
		"tx 0 data":              func(r *abci.ResponseFinalizeBlock) { r.TxResults[0].Data = nil },
		"tx 0 log":               func(r *abci.ResponseFinalizeBlock) { r.TxResults[0].Log = "x" },
		"tx 0 event 0":           func(r *abci.ResponseFinalizeBlock) { r.TxResults[0].Events[0].Attributes[0].Value = "x" },
		"tx 0 event count":       func(r *abci.ResponseFinalizeBlock) { r.TxResults[0].Events = nil },
		"tx result count":        func(r *abci.ResponseFinalizeBlock) { r.TxResults = nil },
		"block event 0":          func(r *abci.ResponseFinalizeBlock) { r.Events[0].Type = "x" },
		"validator updates":      func(r *abci.ResponseFinalizeBlock) { r.ValidatorUpdates = []abci.ValidatorUpdate{{Power: 1}} },
		"next block commit wait": func(r *abci.ResponseFinalizeBlock) { r.NextBlockCommitWait = &abci.CommitWait{Milliseconds: 1} },
	} {
		changed := response()
		change(changed)
		d := diffResponses(7, response(), changed)
		require.NotNil(t, d, where)
		require.Equal(t, where, d.Where)
	}
	other := response()
	other.AppHash = []byte{2}
	require.Nil(t, diffResponses(7, response(), other), "app hashes may differ")
}
