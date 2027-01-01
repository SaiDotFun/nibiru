package app_test

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	clienttx "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx/signing"
	authsigning "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/signing"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	genutiltypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/genutil/types"
	slashingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/keeper"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
)

// updateSDKWiringHashes rewrites the golden app hashes. Run it only on a
// commit whose keeper wiring is the reference.
var updateSDKWiringHashes = flag.Bool("update-sdk-wiring-hashes", false,
	"rewrite testdata/sdk_wiring_apphashes.txt")

const (
	sdkWiringHashesFile = "testdata/sdk_wiring_apphashes.txt"
	wiringChainID       = "nibiru-wiring-1"
)

// wiringActor is a deterministic key pair: an account, and for validators an
// ed25519 consensus key.
type wiringActor struct {
	priv    *secp256k1.PrivKey
	cons    *ed25519.PrivKey
	accNum  uint64
	acc     sdk.AccAddress
	valoper sdk.ValAddress
}

func newWiringActor(name string, accNum uint64) *wiringActor {
	priv := secp256k1.GenPrivKeyFromSecret([]byte("wiring-acc-" + name))
	acc := sdk.AccAddress(priv.PubKey().Address())
	return &wiringActor{
		priv:    priv,
		cons:    ed25519.GenPrivKeyFromSecret([]byte("wiring-cons-" + name)),
		accNum:  accNum,
		acc:     acc,
		valoper: sdk.ValAddress(acc),
	}
}

func nibi(amount int64) sdk.Coin {
	return sdk.NewCoin(appconst.DENOM_UNIBI, sdkmath.NewInt(amount*1_000_000))
}

// wiringChain drives a NibiruApp through ABCI calls with fixed keys and
// times, so two builds with equivalent wiring produce the same app hashes.
type wiringChain struct {
	t       *testing.T
	app     *app.NibiruApp
	header  tmproto.Header
	vals    []*wiringActor
	absent  map[string]bool
	byz     []abci.Misbehavior
	hashes  []string
	seqs    map[string]uint64
	genTime time.Time
}

func (c *wiringChain) signTx(signer *wiringActor, msgs ...sdk.Msg) []byte {
	txConfig := c.app.GetTxConfig()
	builder := txConfig.NewTxBuilder()
	require.NoError(c.t, builder.SetMsgs(msgs...))
	builder.SetGasLimit(2_000_000)
	seq := c.seqs[signer.acc.String()]
	signMode := signing.SignMode_SIGN_MODE_DIRECT
	// The first pass sets the signer info that SIGN_MODE_DIRECT signs over.
	require.NoError(c.t, builder.SetSignatures(signing.SignatureV2{
		PubKey:   signer.priv.PubKey(),
		Data:     &signing.SingleSignatureData{SignMode: signMode},
		Sequence: seq,
	}))
	// Genesis transactions are verified with account number 0.
	accNum := signer.accNum
	if c.header.Height == 0 {
		accNum = 0
	}
	sig, err := clienttx.SignWithPrivKey(signMode, authsigning.SignerData{
		Address:       signer.acc.String(),
		ChainID:       wiringChainID,
		AccountNumber: accNum,
		Sequence:      seq,
		PubKey:        signer.priv.PubKey(),
	}, builder, signer.priv, txConfig, seq)
	require.NoError(c.t, err)
	require.NoError(c.t, builder.SetSignatures(sig))
	bz, err := txConfig.TxEncoder()(builder.GetTx())
	require.NoError(c.t, err)
	c.seqs[signer.acc.String()] = seq + 1
	return bz
}

// deliver runs one signed transaction in the current block and requires it
// to succeed.
func (c *wiringChain) deliver(signer *wiringActor, msgs ...sdk.Msg) {
	res := c.app.DeliverTx(sdk.RequestDeliverTx{Tx: c.signTx(signer, msgs...)})
	require.Equal(c.t, uint32(0), res.Code, "height %d: %s", c.header.Height, res.Log)
}

func (c *wiringChain) votes() abci.CommitInfo {
	ctx := c.app.NewContext(true, c.header)
	var info abci.CommitInfo
	for _, val := range c.vals {
		v, found := c.app.StakingKeeper.GetValidator(ctx, val.valoper)
		if !found || !v.IsBonded() {
			continue
		}
		idFlag := tmproto.BlockIDFlagCommit
		if c.absent[val.valoper.String()] {
			idFlag = tmproto.BlockIDFlagAbsent
		}
		info.Votes = append(info.Votes, abci.VoteInfo{
			Validator: abci.Validator{
				Address: val.cons.PubKey().Address(),
				Power:   v.ConsensusPower(sdk.DefaultPowerReduction),
			},
			BlockIdFlag: idFlag,
		})
	}
	return info
}

// begin opens the next block, five seconds after the previous one.
func (c *wiringChain) begin() {
	lastCommit := c.votes()
	c.header = tmproto.Header{
		ChainID:         wiringChainID,
		Height:          c.header.Height + 1,
		Time:            c.genTime.Add(time.Duration(c.header.Height+1) * 5 * time.Second),
		ProposerAddress: c.vals[0].cons.PubKey().Address(),
	}
	c.app.BeginBlock(sdk.RequestBeginBlock{
		Header:              c.header,
		LastCommitInfo:      lastCommit,
		ByzantineValidators: c.byz,
	})
	c.byz = nil
}

// end closes the block, commits it and records its app hash.
func (c *wiringChain) end() {
	c.app.EndBlock(sdk.RequestEndBlock{Height: c.header.Height})
	res := c.app.Commit()
	c.hashes = append(c.hashes,
		fmt.Sprintf("%d %s", c.header.Height, hex.EncodeToString(res.Data)))
}

func (c *wiringChain) ctx() sdk.Context {
	return c.app.NewContext(true, c.header)
}

func newWiringChain(t *testing.T, vals []*wiringActor, users []*wiringActor) *wiringChain {
	genTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	nibiru := app.NewNibiruApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true,
		sims.EmptyAppOptions{}, baseapp.SetChainID(wiringChainID))
	cdc := nibiru.AppCodec()
	gen := nibiru.DefaultGenesis()

	gen[epochs.ModuleName] = cdc.MustMarshalJSON(epochs.DefaultGenesisFromTime(genTime))
	gen[sudo.ModuleName] = cdc.MustMarshalJSON(&sudo.GenesisState{Sudoers: sudo.Sudoers{
		Root:  testutil.ADDR_SUDO_ROOT,
		Roles: []sudo.RoleMembers{{Role: sudo.RoleWasmDeployer, Members: []string{testutil.ADDR_SUDO_ROOT}}},
	}})

	// Accounts and balances. The genesis fee collector balance gives
	// distribution something to allocate from the second block on.
	var authGen authtypes.GenesisState
	cdc.MustUnmarshalJSON(gen[authtypes.ModuleName], &authGen)
	accounts, err := authtypes.UnpackAccounts(authGen.Accounts)
	require.NoError(t, err)
	var bankGen banktypes.GenesisState
	cdc.MustUnmarshalJSON(gen[banktypes.ModuleName], &bankGen)
	supply := sdk.NewCoins()
	addBalance := func(addr sdk.AccAddress, coin sdk.Coin) {
		bankGen.Balances = append(bankGen.Balances, banktypes.Balance{
			Address: addr.String(), Coins: sdk.NewCoins(coin),
		})
		supply = supply.Add(coin)
	}
	nextAccNum := uint64(len(accounts))
	for _, actor := range append(append([]*wiringActor{}, vals...), users...) {
		actor.accNum = nextAccNum
		nextAccNum++
		accounts = append(accounts, authtypes.NewBaseAccount(actor.acc, nil, actor.accNum, 0))
		addBalance(actor.acc, nibi(1_000))
	}
	addBalance(authtypes.NewModuleAddress(authtypes.FeeCollectorName), nibi(500))
	authGen.Accounts, err = authtypes.PackAccounts(accounts)
	require.NoError(t, err)
	gen[authtypes.ModuleName] = cdc.MustMarshalJSON(&authGen)
	bankGen.Supply = bankGen.Supply.Add(supply...)
	gen[banktypes.ModuleName] = cdc.MustMarshalJSON(&bankGen)

	// Short windows, so jailing, unjailing and unbonding happen within a few
	// dozen blocks.
	var stakingGen stakingtypes.GenesisState
	cdc.MustUnmarshalJSON(gen[stakingtypes.ModuleName], &stakingGen)
	stakingGen.Params.UnbondingTime = 60 * time.Second
	gen[stakingtypes.ModuleName] = cdc.MustMarshalJSON(&stakingGen)

	var slashingGen slashingtypes.GenesisState
	cdc.MustUnmarshalJSON(gen[slashingtypes.ModuleName], &slashingGen)
	slashingGen.Params.SignedBlocksWindow = 10
	slashingGen.Params.MinSignedPerWindow = sdkmath.LegacyMustNewDecFromStr("0.5")
	slashingGen.Params.DowntimeJailDuration = 30 * time.Second
	gen[slashingtypes.ModuleName] = cdc.MustMarshalJSON(&slashingGen)

	c := &wiringChain{
		t: t, app: nibiru, vals: vals, absent: map[string]bool{},
		seqs: map[string]uint64{}, genTime: genTime,
	}

	// Validators join through gentxs, so genutil delivers transactions at
	// genesis and staking hooks run for each new validator and delegation.
	var genTxs []json.RawMessage
	for i, val := range vals {
		msg, err := stakingtypes.NewMsgCreateValidator(
			val.valoper, val.cons.PubKey(), nibi(int64(100-40*i)),
			stakingtypes.Description{Moniker: fmt.Sprintf("val%d", i)},
			stakingtypes.NewCommissionRates(
				sdkmath.LegacyMustNewDecFromStr("0.10"),
				sdkmath.LegacyMustNewDecFromStr("0.20"),
				sdkmath.LegacyMustNewDecFromStr("0.01")),
			sdkmath.OneInt(),
		)
		require.NoError(t, err)
		txBz := c.signTx(val, msg)
		tx, err := nibiru.GetTxConfig().TxDecoder()(txBz)
		require.NoError(t, err)
		jsonTx, err := nibiru.GetTxConfig().TxJSONEncoder()(tx)
		require.NoError(t, err)
		genTxs = append(genTxs, jsonTx)
	}
	gen[genutiltypes.ModuleName] = cdc.MustMarshalJSON(genutiltypes.NewGenesisState(genTxs))

	stateBytes, err := json.Marshal(gen)
	require.NoError(t, err)
	nibiru.InitChain(abci.RequestInitChain{
		Time:            genTime,
		ChainId:         wiringChainID,
		ConsensusParams: sims.DefaultConsensusParams,
		AppStateBytes:   stateBytes,
	})
	return c
}

// TestSDKWiringAppHashes runs blocks that delegate, redelegate, undelegate,
// withdraw rewards and commission, jail a
// validator for downtime and unjail it, and slash one for double signing. It
// compares every block's app hash with hashes recorded from the depinject
// wiring, so explicit keeper construction must reproduce its state exactly.
func TestSDKWiringAppHashes(t *testing.T) {
	valA, valB, valC := newWiringActor("val-a", 0), newWiringActor("val-b", 0), newWiringActor("val-c", 0)
	alice, bob := newWiringActor("alice", 0), newWiringActor("bob", 0)
	c := newWiringChain(t, []*wiringActor{valA, valB, valC}, []*wiringActor{alice, bob})

	// The app hash alone cannot distinguish hooks that write disjoint state.
	hooks, ok := c.app.StakingKeeper.Hooks().(stakingtypes.MultiStakingHooks)
	require.True(t, ok)
	require.Len(t, hooks, 2)
	require.IsType(t, c.app.DistrKeeper.Hooks(), hooks[0])
	require.IsType(t, slashingkeeper.Hooks{}, hooks[1])

	for h := int64(1); h <= 40; h++ {
		// valB stops signing at height 3 and comes back after its unjail.
		c.absent[valB.valoper.String()] = h >= 3 && h < 30
		c.begin()
		switch h {
		case 1:
			c.deliver(alice,
				stakingtypes.NewMsgDelegate(alice.acc, valA.valoper, nibi(50)),
				stakingtypes.NewMsgDelegate(alice.acc, valB.valoper, nibi(20)))
		case 3:
			c.deliver(alice, stakingtypes.NewMsgDelegate(alice.acc, valC.valoper, nibi(10)))
		case 4:
			c.deliver(alice, stakingtypes.NewMsgBeginRedelegate(
				alice.acc, valA.valoper, valC.valoper, nibi(10)))
		case 5:
			c.deliver(alice, stakingtypes.NewMsgUndelegate(alice.acc, valB.valoper, nibi(5)))
		case 8:
			c.deliver(alice,
				distrtypes.NewMsgWithdrawDelegatorReward(alice.acc, valA.valoper),
				distrtypes.NewMsgSetWithdrawAddress(alice.acc, bob.acc))
			c.deliver(valA, distrtypes.NewMsgWithdrawValidatorCommission(valA.valoper))
		case 9:
			// valC double-signed at height 7.
			v, _ := c.app.StakingKeeper.GetValidator(c.ctx(), valC.valoper)
			c.byz = []abci.Misbehavior{{
				Type: abci.MisbehaviorType_DUPLICATE_VOTE,
				Validator: abci.Validator{
					Address: valC.cons.PubKey().Address(),
					Power:   v.ConsensusPower(sdk.DefaultPowerReduction),
				},
				Height:           7,
				Time:             c.genTime.Add(35 * time.Second),
				TotalVotingPower: 200,
			}}
		case 20:
			v, _ := c.app.StakingKeeper.GetValidator(c.ctx(), valB.valoper)
			require.True(t, v.Jailed, "valB should be jailed for downtime")
			v, _ = c.app.StakingKeeper.GetValidator(c.ctx(), valC.valoper)
			require.True(t, v.Jailed, "valC should be jailed for double signing")
		case 28:
			c.deliver(valB, slashingtypes.NewMsgUnjail(valB.valoper))
		case 35:
			c.deliver(alice, distrtypes.NewMsgWithdrawDelegatorReward(alice.acc, valB.valoper))
			c.deliver(valB, distrtypes.NewMsgWithdrawValidatorCommission(valB.valoper))
		}
		c.end()
	}

	// The undelegation from height 5 has matured and paid out.
	require.Empty(t, c.app.StakingKeeper.GetAllUnbondingDelegations(c.ctx(), alice.acc))

	got := strings.Join(c.hashes, "\n") + "\n"
	if *updateSDKWiringHashes {
		require.NoError(t, os.WriteFile(sdkWiringHashesFile, []byte(got), 0o644))
		return
	}
	want, err := os.ReadFile(sdkWiringHashesFile)
	require.NoError(t, err)
	require.Equal(t, string(want), got)
}
