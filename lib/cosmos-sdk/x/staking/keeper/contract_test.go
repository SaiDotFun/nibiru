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

// host has a contract once addr is set, and fails every call with err.
type host struct {
	addr sdk.AccAddress
	err  error
}

func (h *host) XContract(ctx sdk.Context, _ string) (sdk.AccAddress, bool) {
	ctx.GasMeter().ConsumeGas(1_000, "role lookup")
	return h.addr, h.addr != nil
}

func (h *host) Sudo(sdk.Context, sdk.AccAddress, []byte) ([]byte, error) { return nil, h.err }

func (h *host) ExecuteXWithSigner(sdk.Context, string, sdk.AccAddress, []byte, sdk.Coins) ([]byte, error) {
	return nil, h.err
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
	delegator := sdk.AccAddress(PKs[1].Address())
	coins := sdk.NewCoins(sdk.NewInt64Coin("stake", 7))
	var hooks []string
	s.stakingKeeper.BindContract(&host{}, nil, func(_ sdk.Context, hook json.RawMessage) error {
		hooks = append(hooks, string(hook))
		return nil
	})
	gomock.InOrder(
		s.bankKeeper.EXPECT().DelegateCoinsFromAccountToModule(gomock.Any(), delegator, stakingtypes.BondedPoolName, coins),
		s.bankKeeper.EXPECT().SendCoinsFromModuleToModule(gomock.Any(), stakingtypes.BondedPoolName, stakingtypes.NotBondedPoolName, coins),
		s.bankKeeper.EXPECT().BurnCoins(gomock.Any(), stakingtypes.NotBondedPoolName, coins),
	)
	amount := `{"denom":"stake","amount":"7"}`
	_, err := s.stakingKeeper.HandleContractMessage(s.ctx, json.RawMessage(`{"staking":[
		{"delegate_coins":{"delegator":"`+delegator.String()+`","pool":"bonded_tokens_pool","amount":`+amount+`}},
		{"hook":{"a":1}},
		{"move_pool":{"to":"not_bonded_tokens_pool","amount":`+amount+`}},
		{"burn":{"pool":"not_bonded_tokens_pool","amount":`+amount+`}}
	]}`))
	s.Require().NoError(err)
	s.Require().Equal([]string{`{"a":1}`}, hooks)

	// None of these reaches the bank.
	for _, effect := range []string{
		`{"burn":{"pool":"gov","amount":` + amount + `}}`,
		`{"move_pool":{"to":"distribution","amount":` + amount + `}}`,
		`{"delegate_coins":{"delegator":"` + delegator.String() + `","pool":"mint","amount":` + amount + `}}`,
		`{"burn":{"pool":"bonded_tokens_pool","amount":{"denom":"stake","amount":"-7"}}}`,
		`{"mint":{}}`,
	} {
		_, err := s.stakingKeeper.HandleContractMessage(s.ctx, json.RawMessage(`{"staking":[`+effect+`]}`))
		s.Require().Error(err, effect)
	}
}

var _ stakingkeeper.ContractHost = &host{}
