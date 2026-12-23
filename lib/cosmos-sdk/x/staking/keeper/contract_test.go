package keeper_test

import (
	"encoding/json"
	"errors"

	"github.com/golang/mock/gomock"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// The end-to-end comparison with the contract in the VM is
// TestStakingContractMatchesModule in x/wasm/keeper.

// host has a staking contract once addr is set. Every call sends effects to
// the keeper, if there are any, and then fails with err.
type host struct {
	addr    sdk.AccAddress
	err     error
	keeper  *stakingkeeper.Keeper
	effects string
}

func (h *host) call(ctx sdk.Context) ([]byte, error) {
	if h.effects != "" {
		if _, err := h.keeper.HandleContractMessage(ctx, json.RawMessage(`{"staking":[`+h.effects+`]}`)); err != nil {
			return nil, err
		}
	}
	return nil, h.err
}

func (h *host) XContract(ctx sdk.Context, role string) (sdk.AccAddress, bool) {
	ctx.GasMeter().ConsumeGas(1_000, "role lookup")
	return h.addr, h.addr != nil && role == stakingkeeper.ContractRole
}

func (h *host) Sudo(ctx sdk.Context, _ sdk.AccAddress, _ []byte) ([]byte, error) { return h.call(ctx) }

func (h *host) ExecuteXWithSigner(ctx sdk.Context, _ string, _ sdk.AccAddress, _ []byte, _ sdk.Coins) ([]byte, error) {
	return h.call(ctx)
}

func (s *KeeperTestSuite) TestUnregisteredContractChangesNoGas() {
	delegate := func() sdk.Gas {
		ctx := s.ctx.WithGasMeter(sdk.NewGasMeter(1_000_000))
		_, err := s.msgServer.Delegate(ctx, &stakingtypes.MsgDelegate{ValidatorAddress: sdk.ValAddress(PKs[0].Address()).String()})
		s.Require().ErrorIs(err, stakingtypes.ErrNoValidatorFound)
		s.stakingKeeper.GetParams(ctx)
		return ctx.GasMeter().GasConsumed()
	}
	before := delegate()
	s.stakingKeeper.BindContract(&host{}, nil)
	s.Require().Equal(before, delegate())
}

func (s *KeeperTestSuite) TestContractErrorsKeepTheirCode() {
	h := &host{addr: sdk.AccAddress(PKs[0].Address())}
	s.stakingKeeper.BindContract(h, nil)
	delegate := func(err error) error {
		h.err = err
		_, err = s.msgServer.Delegate(s.ctx, &stakingtypes.MsgDelegate{
			DelegatorAddress: sdk.AccAddress(PKs[1].Address()).String(), Amount: sdk.NewInt64Coin("stake", 1),
		})
		return err
	}

	err := delegate(wasmtypes.ErrExecuteFailed.Wrap("staking/3: validator does not exist"))
	s.Require().ErrorIs(err, stakingtypes.ErrNoValidatorFound)
	s.Require().EqualError(err, "validator does not exist")

	err = delegate(wasmtypes.ErrExecuteFailed.Wrap("sdk/18: bad denom: invalid request"))
	s.Require().ErrorIs(err, sdkerrors.ErrInvalidRequest)
	s.Require().EqualError(err, "bad denom: invalid request")

	for _, other := range []error{
		wasmtypes.ErrExecuteFailed.Wrap("division by zero"),
		errors.New("staking/3: not from the contract"),
	} {
		s.Require().Equal(other, delegate(other))
	}
}

func (s *KeeperTestSuite) TestContractEffects() {
	signer := sdk.AccAddress(PKs[1].Address())
	coins := sdk.NewCoins(sdk.NewInt64Coin("stake", 7))
	h := &host{addr: sdk.AccAddress(PKs[0].Address()), keeper: s.stakingKeeper}
	var batches [][]json.RawMessage
	s.stakingKeeper.BindContract(h, nil, func(_ sdk.Context, hooks []json.RawMessage) error {
		batches = append(batches, hooks)
		return nil
	})
	send := func(effects string) error {
		h.effects = effects
		_, err := s.msgServer.Delegate(s.ctx, &stakingtypes.MsgDelegate{
			DelegatorAddress: signer.String(), Amount: sdk.NewInt64Coin("stake", 7),
		})
		return err
	}
	amount := `"amount":{"denom":"stake","amount":"7"}`
	delegate := func(from sdk.AccAddress, pool string) string {
		return `{"delegate_coins":{"delegator":"` + from.String() + `","pool":"` + pool + `",` + amount + `}}`
	}

	gomock.InOrder(
		s.bankKeeper.EXPECT().DelegateCoinsFromAccountToModule(gomock.Any(), signer, stakingtypes.BondedPoolName, coins),
		s.bankKeeper.EXPECT().SendCoinsFromModuleToModule(gomock.Any(), stakingtypes.BondedPoolName, stakingtypes.NotBondedPoolName, coins),
		s.bankKeeper.EXPECT().BurnCoins(gomock.Any(), stakingtypes.NotBondedPoolName, coins),
	)
	s.Require().NoError(send(`{"hook":{"a":1}},` + delegate(signer, "bonded_tokens_pool") + `,{"hook":{"b":2}},
		{"move_pool":{"to":"not_bonded_tokens_pool",` + amount + `}},
		{"burn":{"pool":"not_bonded_tokens_pool",` + amount + `}}`))
	s.Require().Equal([][]json.RawMessage{{[]byte(`{"a":1}`), []byte(`{"b":2}`)}}, batches)

	// A hook that pays rewards waits for the effects before it.
	batches = nil
	s.Require().NoError(send(`{"hook":{"a":1}},{"event":{"type":"x","attributes":[]}},
		{"hook":{"after_validator_removed":{}}},{"hook":{"b":2}}`))
	s.Require().Equal([][]json.RawMessage{
		{[]byte(`{"a":1}`)}, {[]byte(`{"after_validator_removed":{}}`), []byte(`{"b":2}`)},
	}, batches)

	// None of these reaches the bank.
	for _, effect := range []string{
		delegate(sdk.AccAddress(PKs[2].Address()), "bonded_tokens_pool"),
		delegate(signer, "mint"),
		`{"burn":{"pool":"gov",` + amount + `}}`,
		`{"move_pool":{"to":"distribution",` + amount + `}}`,
		`{"burn":{"pool":"bonded_tokens_pool","amount":{"denom":"stake","amount":"-7"}}}`,
		`{"burn":{"pool":"bonded_tokens_pool",` + amount + `,"extra":1}}`,
		`{"burn":{"pool":"bonded_tokens_pool",` + amount + `},"move_pool":{"to":"bonded_tokens_pool",` + amount + `}}`,
		`{"mint":{}}`,
		`{}`,
	} {
		s.Require().Error(send(effect), effect)
	}

	// Nobody signs the end of a block or a direct call.
	h.effects = delegate(signer, "bonded_tokens_pool")
	s.Require().Panics(func() { s.stakingKeeper.BlockValidatorUpdates(s.ctx) })
	_, err := h.call(s.ctx)
	s.Require().ErrorIs(err, sdkerrors.ErrUnauthorized)
}

func (s *KeeperTestSuite) TestSlashNeedsTheSlashingContract() {
	s.stakingKeeper.BindContract(&host{addr: sdk.AccAddress(PKs[0].Address())}, nil)
	s.Require().PanicsWithValue("x/staking is active without x/slashing", func() {
		s.stakingKeeper.Slash(s.ctx, sdk.ConsAddress(PKs[1].Address()), 0, 1, sdk.OneDec())
	})
}

var _ stakingkeeper.ContractHost = &host{}
