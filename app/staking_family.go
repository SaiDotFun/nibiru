package app

// Stakingnet integration (local side branch, not for a PR): staking, slashing,
// distribution and gov as contracts, activated by one upgrade.

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"fmt"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	"io"
	"os"
	"sort"
	"time"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	distrkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/keeper"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence"
	evidencekeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/keeper"
	nativeslashing "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing"
	slashingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/keeper"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/slashing"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// UpgradeStakingFamily is the plan name of the upgrade that activates the
// four contracts.
const UpgradeStakingFamily = "x-staking-family"

var (
	//go:embed stakingnet/x_staking.wasm.gz
	xStakingWasmGz []byte
	//go:embed stakingnet/x_slashing.wasm.gz
	xSlashingWasmGz []byte
	//go:embed stakingnet/x_gov.wasm.gz
	xGovWasmGz []byte
)

func gunzip(bz []byte) []byte {
	r, err := gzip.NewReader(bytes.NewReader(bz))
	if err != nil {
		panic(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		panic(err)
	}
	return out
}

func blockedList() (out []string) {
	for addr := range BlockedAddresses() {
		out = append(out, addr)
	}
	sort.Strings(out)
	return out
}

func xGovWasm() []byte { return gunzip(xGovWasmGz) }

func (app *NibiruApp) slashingContract() slashing.Contract {
	return slashing.NewContract(&app.WasmKeeper, wasmkeeper.NewDefaultPermissionKeeper(&app.WasmKeeper))
}

// slashingModule runs x/slashing's BeginBlock on the contract once it is
// registered. The contract also handles evidence, see evidenceModule.
type slashingModule struct {
	nativeslashing.AppModule
	contract slashing.Contract
	server   slashing.Server
}

// ExportGenesis reads the contract once it is active: the native store is
// empty then.
func (m slashingModule) ExportGenesis(ctx sdk.Context, cdc codec.JSONCodec) json.RawMessage {
	if !m.contract.Active(ctx) {
		return m.AppModule.ExportGenesis(ctx, cdc)
	}
	genesis, err := m.server.ExportGenesis(exportCtx(ctx))
	if err != nil {
		panic(fmt.Errorf("export x-slashing contract: %w", err))
	}
	return cdc.MustMarshalJSON(genesis)
}

func (m slashingModule) BeginBlock(ctx sdk.Context, req sdk.RequestBeginBlock) {
	if m.contract.Active(ctx) {
		m.contract.BeginBlock(ctx, req)
		return
	}
	m.AppModule.BeginBlock(ctx, req)
}

type evidenceModule struct {
	evidence.AppModule
	contract slashing.Contract
	server   slashing.EvidenceServer
}

func (m evidenceModule) ExportGenesis(ctx sdk.Context, cdc codec.JSONCodec) json.RawMessage {
	if !m.contract.Active(ctx) {
		return m.AppModule.ExportGenesis(ctx, cdc)
	}
	genesis, err := m.server.ExportGenesis(exportCtx(ctx))
	if err != nil {
		panic(fmt.Errorf("export x-slashing evidence: %w", err))
	}
	return cdc.MustMarshalJSON(genesis)
}

func (m evidenceModule) BeginBlock(ctx sdk.Context, req sdk.RequestBeginBlock) {
	if m.contract.Active(ctx) {
		return
	}
	m.AppModule.BeginBlock(ctx, req)
}

// wrapStakingFamilyModules swaps the BeginBlock of the depinject modules.
// Their services are registered already; the slashing keeper's route sends
// them on to the contract.
func (app *NibiruApp) wrapStakingFamilyModules() {
	c := app.slashingContract()
	// Unjail, UpdateParams and the slashing queries go to the contract once it
	// is active: the native records are gone after activation.
	server := slashing.NewServer(c, app.slashingKeeper.GetAuthority(),
		slashingkeeper.NewMsgServerImpl(app.slashingKeeper), app.slashingKeeper)
	app.slashingKeeper.RouteToContract(c.Active, server, server)
	evidenceServer := slashing.NewEvidenceServer(c, app.evidenceKeeper)
	app.evidenceKeeper.RouteToContract(c.Active, evidenceServer)
	mods := app.ModuleManager.Modules
	mods["slashing"] = slashingModule{mods["slashing"].(nativeslashing.AppModule), c, server}
	mods["evidence"] = evidenceModule{mods["evidence"].(evidence.AppModule), c, evidenceServer}
}

// slashingHook passes x-staking's after_validator_bonded to x-slashing, which
// creates the signing info, as the native hook does.
func (app *NibiruApp) slashingHook(ctx sdk.Context, hooks []json.RawMessage) error {
	for _, raw := range hooks {
		if err := app.slashingHookOne(ctx, raw); err != nil {
			return err
		}
	}
	return nil
}

func (app *NibiruApp) slashingHookOne(ctx sdk.Context, raw json.RawMessage) error {
	var hook struct {
		Bonded *struct {
			Validator string `json:"validator"`
			ConsAddr  string `json:"cons_addr"`
		} `json:"after_validator_bonded"`
	}
	if err := json.Unmarshal(raw, &hook); err != nil || hook.Bonded == nil {
		return err
	}
	cons, err := sdk.ConsAddressFromBech32(hook.Bonded.ConsAddr)
	if err != nil {
		return err
	}
	val, err := sdk.ValAddressFromBech32(hook.Bonded.Validator)
	if err != nil {
		return err
	}
	return app.slashingContract().AfterValidatorBonded(ctx, cons, val)
}

// recordValues reads named records out of a mapping, for instantiate messages.
func recordValues(ctx sdk.Context, records mapping.RecordsFunc, keys ...string) (map[string]json.RawMessage, error) {
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	out := map[string]json.RawMessage{}
	err := records(ctx, func(key, value []byte) error {
		if want[string(key)] {
			out[string(key)] = append(json.RawMessage{}, value...)
		}
		return nil
	})
	return out, err
}

// legacyStore lists every Go record the contract takes over, from m16's
// inventory. Keep records (staking's historical info, D10) stay.
func legacyStore(module string) (keys, prefixes [][]byte) {
	for _, p := range mapping.Inventory()[module] {
		switch {
		case p.Action == mapping.Keep:
		case p.Exact:
			keys = append(keys, p.Key)
		default:
			prefixes = append(prefixes, p.Key)
		}
	}
	return keys, prefixes
}

func (app *NibiruApp) familyContract(name string, code []byte, records mapping.RecordsFunc,
	instantiate func(sdk.Context) (map[string]any, error),
) xcontract.Contract[xcontract.None] {
	keys, prefixes := legacyStore(name)
	return xcontract.Contract[xcontract.None]{
		Wasm: &app.WasmKeeper, Role: "x/" + name, Label: "x-" + name,
		Creator: authtypes.NewModuleAddress("x-" + name),
		Code:    code, Store: app.UnsafeFindStoreKey(name), Records: records,
		LegacyKeys: keys, LegacyPrefixes: prefixes, Instantiate: instantiate,
	}
}

// ActivateStakingFamily checks every Go store with m16's Verify, then
// activates staking, slashing and distribution together and gov after them
// (gov's description needs the staking address). Nothing is written unless
// all four succeed.
func (app *NibiruApp) ActivateStakingFamily(ctx sdk.Context) error {
	key := app.UnsafeFindStoreKey
	kv := func(name string) storetypes.KVStore { return ctx.KVStore(key(name)) }
	if _, err := mapping.Verify(mapping.Stores{
		Bank: kv("bank"), Staking: kv("staking"), Slashing: kv("slashing"),
		Distribution: kv("distribution"), Gov: kv("gov"), TokenFactory: kv("tokenfactory"), EVM: kv("evm"), Evidence: kv("evidence"),
	}, blockedList()); err != nil {
		return fmt.Errorf("verify Go stores: %w", err)
	}

	return app.activateStakingFamily(ctx, app.stakingFamily()...)
}

// stakingFamily describes the x-staking, x-slashing and x-distribution
// contracts. x-slashing also takes the x/evidence records.
func (app *NibiruApp) stakingFamily() []xcontract.Contract[xcontract.None] {
	key := app.UnsafeFindStoreKey
	staking := app.familyContract("staking", gunzip(xStakingWasmGz), mapping.StakingRecords(key("staking")),
		func(ctx sdk.Context) (map[string]any, error) {
			sp := app.StakingKeeper.GetParams(ctx)
			return map[string]any{"params": map[string]any{
				"unbonding_time": fmt.Sprint(sp.UnbondingTime.Nanoseconds()), "max_validators": sp.MaxValidators,
				"max_entries": sp.MaxEntries, "historical_entries": sp.HistoricalEntries,
				"bond_denom": sp.BondDenom, "min_commission_rate": sp.MinCommissionRate.String(),
			}}, nil
		})
	slashRecords := mapping.SlashingRecords(key("slashing"))
	evidenceRecords := mapping.EvidenceRecords(key("evidence"))
	slash := app.familyContract("slashing", gunzip(xSlashingWasmGz),
		func(ctx sdk.Context, emit xcontract.Emit) error {
			if err := slashRecords(ctx, emit); err != nil {
				return err
			}
			return evidenceRecords(ctx, emit)
		},
		func(ctx sdk.Context) (map[string]any, error) {
			rec, err := recordValues(ctx, slashRecords, "authority", "params")
			if err != nil {
				return nil, err
			}
			return map[string]any{"authority": rec["authority"], "params": rec["params"],
				"signing_infos": []any{}, "evidence": []any{}}, nil
		})
	return []xcontract.Contract[xcontract.None]{staking, slash, app.DistributionContract()}
}

// InitStakingFamily checks the family contracts restored by Wasm genesis
// against the native genesis and removes the native records, as the leaf
// contracts' InitContract does. Without restored instances it does nothing.
func (app *NibiruApp) InitStakingFamily(ctx sdk.Context) error {
	// x-slashing keeps running counters; settle them into the stored signing
	// infos so the restored records equal the native genesis (m1, m16).
	if c := app.slashingContract(); c.Active(ctx) {
		if err := c.Settle(ctx); err != nil {
			return fmt.Errorf("settle x-slashing: %w", err)
		}
	}
	for _, c := range app.stakingFamily() {
		if err := c.Init(ctx, false); err != nil {
			return fmt.Errorf("initialize %s: %w", c.Label, err)
		}
	}
	if _, active := app.WasmKeeper.XContract(ctx, "x/slashing"); active {
		clearLegacy(ctx.KVStore(app.UnsafeFindStoreKey("evidence")), "evidence")
	}
	return app.xGovKeeper.InitContract(ctx)
}

// stakingTrio must switch together: x-staking jails through x-slashing and
// pays hooks into x-distribution, so one without the others halts the chain.
var stakingTrio = []string{"x/staking", "x/slashing", "x/distribution"}

func (app *NibiruApp) activateStakingFamily(ctx sdk.Context, contracts ...xcontract.Contract[xcontract.None]) error {
	roles := map[string]bool{}
	activations := make([]xcontract.Activation, len(contracts))
	for i, c := range contracts {
		roles[c.Role] = true
		activations[i] = c
	}
	for _, role := range stakingTrio {
		if !roles[role] {
			return fmt.Errorf("refuse to activate the staking family without %s", role)
		}
	}
	cache, commit := ctx.CacheContext()
	if err := xcontract.ActivateAll(cache, activations...); err != nil {
		return err
	}
	// x-slashing took the evidence records too; its Store is the slashing
	// store, so the x/evidence records are removed here.
	clearLegacy(cache.KVStore(app.UnsafeFindStoreKey("evidence")), "evidence")
	grant := wasmkeeper.XGrant{Module: distrtypes.ModuleName, SendFromModule: true, SendFromCaller: true}
	if err := app.WasmKeeper.SetXGrant(cache, distrkeeper.ContractRole, grant); err != nil {
		return fmt.Errorf("grant x-distribution: %w", err)
	}
	if err := app.xGovKeeper.ActivateContract(cache); err != nil {
		return fmt.Errorf("activate x-gov: %w", err)
	}
	commit()
	return nil
}

// UpgradeAllEight activates the leaf contracts (sudo, epochs, mint,
// tokenfactory) and the staking family in one upgrade, all or nothing.
const UpgradeAllEight = "x-all-eight"

func (app *NibiruApp) setupStakingFamilyUpgrade() {
	// shortcut: one build plays both binaries of the upgrade. With this set,
	// the node runs as the old binary and halts at the plan height.
	if os.Getenv("NIBIRU_STAKINGNET_PRE") != "" {
		return
	}
	leaf := upgrades.UpgradeLeafContracts.Handler.Handler(app.ModuleManager, app.Configurator(), &app.PublicKeepers)
	app.UpgradeKeeper.SetUpgradeHandler(UpgradeAllEight,
		func(ctx sdk.Context, plan upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
			cache, commit := ctx.CacheContext()
			versions, err := leaf(cache, plan, fromVM) // migrations + leaf contracts
			if err != nil {
				return nil, err
			}
			if err := app.ActivateStakingFamily(cache); err != nil {
				return nil, err
			}
			commit()
			return versions, nil
		})
	app.UpgradeKeeper.SetUpgradeHandler(UpgradeStakingFamily,
		func(ctx sdk.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
			versions, err := app.ModuleManager.RunMigrations(ctx, app.Configurator(), fromVM)
			if err != nil {
				return nil, err
			}
			return versions, app.ActivateStakingFamily(ctx)
		})
}

var _ stakingkeeper.ContractHooks = (*NibiruApp)(nil).slashingHook

// M4SlashingKeeper is for tests of the routed slashing servers.
func (app *NibiruApp) M4SlashingKeeper() slashingkeeper.Keeper { return app.slashingKeeper }

// M4ActivateStakingFamilyWithout runs the activation with one role left out,
// for the test that the handler refuses.
func (app *NibiruApp) M4ActivateStakingFamilyWithout(ctx sdk.Context, role string) error {
	var cs []xcontract.Contract[xcontract.None]
	for _, c := range []xcontract.Contract[xcontract.None]{
		app.familyContract("staking", gunzip(xStakingWasmGz), mapping.StakingRecords(app.UnsafeFindStoreKey("staking")), nil),
		app.familyContract("slashing", gunzip(xSlashingWasmGz), mapping.SlashingRecords(app.UnsafeFindStoreKey("slashing")), nil),
		app.DistributionContract(),
	} {
		if c.Role != role {
			cs = append(cs, c)
		}
	}
	return app.activateStakingFamily(ctx, cs...)
}

// M4EvidenceKeeper is for tests of the routed evidence queries.
func (app *NibiruApp) M4EvidenceKeeper() evidencekeeper.Keeper { return app.evidenceKeeper }

// clearLegacy deletes the module's records that m16's inventory moves.
func clearLegacy(store storetypes.KVStore, module string) {
	keys, prefixes := legacyStore(module)
	for _, k := range keys {
		store.Delete(k)
	}
	for _, p := range prefixes {
		var drop [][]byte
		it := storetypes.KVStorePrefixIterator(store, p)
		for ; it.Valid(); it.Next() {
			drop = append(drop, it.Key())
		}
		it.Close()
		for _, k := range drop {
			store.Delete(k)
		}
	}
}

// exportCtx gives the export context a block time: m10's ExportGenesis reads
// through smart queries, and the Wasm env refuses a zero time.
// shortcut: placeholder time, until x/slashing's export reads the store.
func exportCtx(ctx sdk.Context) sdk.Context {
	if ctx.BlockTime().IsZero() {
		return ctx.WithBlockTime(time.Unix(1, 0))
	}
	return ctx
}
