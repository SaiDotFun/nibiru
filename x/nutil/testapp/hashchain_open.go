package testapp

import (
	"encoding/json"
	"fmt"
	"math/rand"

	tmdb "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"

	"github.com/NibiruChain/nibiru/v2/app"
)

// OpenHashChain is NewHashChain on a database and node home that outlive the
// process, so one binary can write a chain and another can continue it. On an
// empty db it runs InitChain and begins block 1. Otherwise it resumes from the
// last commit: account sequences come from state and the next block begins.
func OpenHashChain(db tmdb.DB, home string, numAccounts int) (*HashChain, error) {
	nibiru := app.NewNibiruApp(
		log.NewNopLogger(), db, nil, true, sims.NewAppOptionsWithFlagHome(home),
		baseapp.SetChainID(HashChainID))
	c := &HashChain{
		App:       nibiru,
		Validator: ed25519.GenPrivKeyFromSecret([]byte("hashchain validator")),
		seqs:      make([]uint64, numAccounts),
		rng:       rand.New(rand.NewSource(1)),
	}
	for i := 0; i < numAccounts; i++ {
		c.Accounts = append(c.Accounts, secp256k1.GenPrivKeyFromSecret(
			[]byte(fmt.Sprintf("hashchain account %d", i))))
	}

	last := nibiru.LastBlockHeight()
	if last == 0 {
		stateBytes, err := json.Marshal(c.genesis())
		if err != nil {
			return nil, err
		}
		nibiru.InitChain(abci.RequestInitChain{
			Time:            HashChainGenesisTime,
			ChainId:         HashChainID,
			ConsensusParams: sims.DefaultConsensusParams,
			AppStateBytes:   stateBytes,
		})
		c.beginBlock(1)
		return c, nil
	}

	ctx := nibiru.NewContext(true, tmproto.Header{ChainID: HashChainID, Height: last})
	for i := range c.Accounts {
		acc := nibiru.AccountKeeper.GetAccount(ctx, c.Addr(i))
		if acc == nil {
			return nil, fmt.Errorf("account %d does not exist at height %d", i, last)
		}
		c.seqs[i] = acc.GetSequence()
	}
	c.beginBlock(last + 1)
	return c, nil
}
