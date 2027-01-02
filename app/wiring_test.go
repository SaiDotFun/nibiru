package app_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

var updateWiring = flag.Bool("update-wiring", false,
	"rewrite testdata/wiring.golden.json from the current app")

const wiringGolden = "testdata/wiring.golden.json"

// wiringReport is what must stay identical when the app's construction
// changes: module orders, store keys, module accounts, authorities, the
// registered interface implementations, the app hash of a short chain, and
// the hash of its exported genesis.
type wiringReport struct {
	Modules           []string            `json:"modules"`
	OrderBeginBlocker []string            `json:"order_begin_blockers"`
	OrderEndBlocker   []string            `json:"order_end_blockers"`
	OrderInitGenesis  []string            `json:"order_init_genesis"`
	OrderExport       []string            `json:"order_export_genesis"`
	OrderMigrations   []string            `json:"order_migrations"`
	StoreKeys         []string            `json:"store_keys"`
	ModuleAccPerms    map[string][]string `json:"module_account_permissions"`
	BlockedAddrs      []string            `json:"blocked_addresses"`
	Authorities       map[string]string   `json:"authorities"`
	Interfaces        map[string][]string `json:"interfaces"`
	AppHashes         []string            `json:"app_hashes"`
	ExportHash        string              `json:"export_sha256"`
}

func TestWiringGolden(t *testing.T) {
	got := buildWiringReport(t)
	bz, err := json.MarshalIndent(got, "", "  ")
	require.NoError(t, err)
	bz = append(bz, '\n')
	if *updateWiring {
		require.NoError(t, os.WriteFile(wiringGolden, bz, 0o644))
	}
	want, err := os.ReadFile(wiringGolden)
	require.NoError(t, err)
	require.Equal(t, string(want), string(bz))

	// Pin the migration order independently so regenerating the golden cannot hide a change.
	require.Equal(t, []string{
		"bank", "consensus", "distribution", "epochs", "evidence", "evm",
		"genmsg", "genutil", "gov", "inflation", "params", "slashing",
		"staking", "sudo", "tokenfactory", "upgrade", "wasm", "auth",
	}, got.OrderMigrations)

	// The chain run is deterministic, so a second run gives the same hashes.
	again := buildWiringReport(t)
	require.Equal(t, got.AppHashes, again.AppHashes)
	require.Equal(t, got.ExportHash, again.ExportHash)
}

func buildWiringReport(t *testing.T) wiringReport {
	t.Helper()
	chain, err := testapp.NewHashChain(2)
	require.NoError(t, err)
	nibiru := chain.App
	mm := nibiru.ModuleManager

	r := wiringReport{
		OrderBeginBlocker: mm.OrderBeginBlockers,
		OrderEndBlocker:   mm.OrderEndBlockers,
		OrderInitGenesis:  mm.OrderInitGenesis,
		OrderExport:       mm.OrderExportGenesis,
		OrderMigrations:   module.DefaultMigrationsOrder(mm.ModuleNames()),
		ModuleAccPerms:    map[string][]string{},
		Authorities: map[string]string{
			"auth":         nibiru.AccountKeeper.GetAuthority(),
			"bank":         nibiru.BankKeeper.GetAuthority(),
			"staking":      nibiru.StakingKeeper.GetAuthority(),
			"distribution": nibiru.DistrKeeper.GetAuthority(),
		},
		Interfaces: map[string][]string{},
	}
	for name := range mm.Modules {
		r.Modules = append(r.Modules, name)
	}
	sort.Strings(r.Modules)
	for _, key := range nibiru.GetStoreKeys() {
		r.StoreKeys = append(r.StoreKeys, fmt.Sprintf("%T %s", key, key.Name()))
	}
	sort.Strings(r.StoreKeys)
	for name, perms := range nibiru.AccountKeeper.GetModulePermissions() {
		r.ModuleAccPerms[name] = append([]string{}, perms.GetPermissions()...)
	}
	for addr, blocked := range nibiru.BankKeeper.GetBlockedAddresses() {
		if blocked {
			r.BlockedAddrs = append(r.BlockedAddrs, addr)
		}
	}
	sort.Strings(r.BlockedAddrs)
	registry := nibiru.InterfaceRegistry()
	for _, iface := range registry.ListAllInterfaces() {
		impls := registry.ListImplementations(iface)
		sort.Strings(impls)
		r.Interfaces[iface] = impls
	}

	// Genesis plus five blocks of bank sends, to an existing account and to
	// a new one.
	for height := int64(1); height <= 5; height++ {
		fresh := sdk.AccAddress(fmt.Sprintf("wiring-recipient-%03d", height))
		for _, to := range []sdk.AccAddress{chain.Addr(1), fresh} {
			_, err := chain.Deliver(0, banktypes.NewMsgSend(chain.Addr(0), to,
				sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1_000+height))))
			require.NoError(t, err)
		}
		chain.Commit()
	}
	r.AppHashes = chain.Hashes

	// Export after the last commit covers export order and every module's
	// ExportGenesis.
	exported, err := nibiru.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	sum := sha256.Sum256(exported.AppState)
	r.ExportHash = hex.EncodeToString(sum[:])
	return r
}

func TestHashChainAfterRejectedSend(t *testing.T) {
	chain, err := testapp.NewHashChain(2)
	require.NoError(t, err)
	send := func(n int64) error {
		_, err := chain.Deliver(0, banktypes.NewMsgSend(chain.Addr(0), chain.Addr(1),
			sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, n))))
		return err
	}
	require.Error(t, send(0))
	require.NoError(t, send(1000))
}
