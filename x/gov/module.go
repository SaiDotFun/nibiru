package gov

import (
	"encoding/json"
	"fmt"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	sdkgov "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov"
	govkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/keeper"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	v1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1beta1"
)

// AppModule is the native gov module with every entry point that reads or
// writes proposals routed through Keeper.
type AppModule struct {
	sdkgov.AppModule
	k              Keeper
	legacySubspace govtypes.ParamSubspace
}

// NewAppModule wraps the native module. legacySubspace serves its migrations.
func NewAppModule(native sdkgov.AppModule, k Keeper, legacySubspace govtypes.ParamSubspace) AppModule {
	return AppModule{native, k, legacySubspace}
}

// RegisterServices registers the native services on the routing servers.
func (am AppModule) RegisterServices(cfg module.Configurator) {
	msgs := NewMsgServer(am.k)
	v1.RegisterMsgServer(cfg.MsgServer(), msgs)
	v1beta1.RegisterMsgServer(cfg.MsgServer(),
		govkeeper.NewLegacyMsgServerImpl(am.k.native.GetAuthority(), msgs))

	queries := NewQueryServer(am.k)
	v1.RegisterQueryServer(cfg.QueryServer(), queries)
	v1beta1.RegisterQueryServer(cfg.QueryServer(), govkeeper.NewLegacyQueryServer(queries))

	m := govkeeper.NewMigrator(am.k.native, am.legacySubspace)
	for i, migrate := range []module.MigrationHandler{m.Migrate1to2, m.Migrate2to3, m.Migrate3to4} {
		if err := cfg.RegisterMigration(govtypes.ModuleName, uint64(i+1), migrate); err != nil {
			panic(fmt.Sprintf("register x/gov migration from version %d: %v", i+1, err))
		}
	}
}

// RegisterInvariants registers the deposit invariant. After activation the
// native store is empty and the contract accounts for the deposits.
func (am AppModule) RegisterInvariants(ir sdk.InvariantRegistry) {
	native := govkeeper.ModuleAccountInvariant(am.k.native, am.k.bank)
	ir.RegisterRoute(govtypes.ModuleName, "module-account", func(ctx sdk.Context) (string, bool) {
		if _, active := am.k.contractAddr(ctx); active {
			return "", false
		}
		return native(ctx)
	})
}

// EndBlock closes expired proposals. It returns no validator updates.
func (am AppModule) EndBlock(ctx sdk.Context, _ sdk.RequestEndBlock) []abci.ValidatorUpdate {
	am.k.EndBlock(ctx)
	return []abci.ValidatorUpdate{}
}

// ExportGenesis exports the same genesis whether or not the contract is active.
func (am AppModule) ExportGenesis(ctx sdk.Context, cdc codec.JSONCodec) json.RawMessage {
	if _, active := am.k.contractAddr(ctx); !active {
		return am.AppModule.ExportGenesis(ctx, cdc)
	}
	genesis, err := am.k.contractGenesis(ctx)
	if err != nil {
		panic(fmt.Errorf("export x-gov contract: %w", err))
	}
	return cdc.MustMarshalJSON(genesis)
}

func (k Keeper) contractGenesis(ctx sdk.Context) (*v1.GenesisState, error) {
	addr, _ := k.contractAddr(ctx)
	store := k.state(ctx, addr)
	nextID, _, err := load[uint64](store, nextProposalIDKey)
	if err != nil {
		return nil, err
	}
	record, _, err := load[paramsRecord](store, paramsKey)
	if err != nil {
		return nil, err
	}
	params := record.sdk()
	genesis := &v1.GenesisState{StartingProposalId: nextID, Params: &params}

	err = eachRecord(store, proposalsPrefix, func(_ []byte, r proposalRecord) error {
		proposal, err := withMessages(store, r)
		genesis.Proposals = append(genesis.Proposals, proposal)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, proposal := range genesis.Proposals {
		id := proposal.Id
		err = eachRecord(store, depositsPrefix(id), func(depositor []byte, amount sdk.Coins) error {
			genesis.Deposits = append(genesis.Deposits, &v1.Deposit{
				ProposalId: id, Depositor: string(depositor), Amount: amount,
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
		err = eachRecord(store, votesPrefix(id), func(voter []byte, r voteRecord) error {
			vote, err := r.sdk(id, string(voter))
			genesis.Votes = append(genesis.Votes, vote)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return genesis, nil
}

func eachRecord[T any](store sdk.KVStore, namespace []byte, handle func(key []byte, record T) error) error {
	iter := prefix.NewStore(store, namespace).Iterator(nil, nil)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		var record T
		if err := json.Unmarshal(iter.Value(), &record); err != nil {
			return fmt.Errorf("decode x-gov record %x: %w", append(namespace, iter.Key()...), err)
		}
		if err := handle(iter.Key(), record); err != nil {
			return err
		}
	}
	return nil
}
