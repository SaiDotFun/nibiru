package upgrades

import (
	store "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"


	"github.com/NibiruChain/nibiru/v2/x/mint"
)

var (
	// Tests the upgrade process and move to newer version of rocksdb
	Upgrade1_0_1 = NewVanillaUpgrade("v1.0.1")

	// Newer version of the Cosmos-SDK
	Upgrade1_0_2 = NewVanillaUpgrade("v1.0.2")

	// Newer version of the Cosmos-SDK
	Upgrade1_0_3 = NewVanillaUpgrade("v1.0.3")

	Upgrade1_1_0 = Upgrade{
		UpgradeName: "v1.1.0",
		Handler:     DefaultUpgradeHandler{},
		StoreUpgrades: store.StoreUpgrades{
			Added: []string{mint.ModuleName},
		},
	}

	Upgrade1_2_0 = NewVanillaUpgrade("v1.2.0")

	Upgrade1_3_0 = Upgrade{
		UpgradeName: "v1.3.0",
		Handler:     DefaultUpgradeHandler{},
		StoreUpgrades: store.StoreUpgrades{
			Added: []string{"icacontroller", "icahost"},
		},
	}

	Upgrade1_4_0 = NewVanillaUpgrade("v1.4.0")

	Upgrade1_5_0 = NewVanillaUpgrade("v1.5.0")
)

