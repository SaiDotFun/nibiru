package flatshadow

import (
	"errors"
	"sync"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
)

// GuardSigner closes admission to both signing methods before the worker
// writes its diagnostic or waits for the server to shut down.
func GuardSigner(db dbm.DB, logger log.Logger) func(cmttypes.PrivValidator) cmttypes.PrivValidator {
	worker := workerFor(db)
	if worker == nil {
		return nil
	}
	return func(pv cmttypes.PrivValidator) cmttypes.PrivValidator {
		return &guardedSigner{PrivValidator: pv, worker: worker, logger: logger}
	}
}

type guardedSigner struct {
	cmttypes.PrivValidator
	worker *historyWorker
	logger log.Logger
	first  sync.Once
}

var errComparisonFailed = errors.New("signing stopped after confirmed flat store damage")

func (g *guardedSigner) SignVote(chain string, v *tmproto.Vote) error {
	if g.worker.blocked.Load() {
		return errComparisonFailed
	}
	if err := g.PrivValidator.SignVote(chain, v); err != nil {
		return err
	}
	if g.worker.blocked.Load() {
		return errComparisonFailed
	}
	g.first.Do(func() {
		g.logger.Info("validator signed its first vote on flat state since startup", "height", v.Height)
	})
	return nil
}

func (g *guardedSigner) SignProposal(chain string, p *tmproto.Proposal) error {
	if g.worker.blocked.Load() {
		return errComparisonFailed
	}
	if err := g.PrivValidator.SignProposal(chain, p); err != nil {
		return err
	}
	if g.worker.blocked.Load() {
		return errComparisonFailed
	}
	return nil
}
