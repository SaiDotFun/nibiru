package keepers

import (
	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/docs/statik"
	authkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/keeper"
	distrkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/keeper"
	feegrantkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/feegrant/keeper"
	govkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/keeper"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"

	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"

	// ---------------------------------------------------------------

	// ---------------------------------------------------------------
	// Nibiru Custom Modules

	upgradekeeper "github.com/NibiruChain/nibiru/v2/x/upgrade/keeper"

	"github.com/NibiruChain/nibiru/v2/app/wasmext"
	evmstate "github.com/NibiruChain/nibiru/v2/evm/evmstate"
	consensuskeeper "github.com/NibiruChain/nibiru/v2/x/consensus/keeper"
	devgaskeeper "github.com/NibiruChain/nibiru/v2/x/devgas/v1/keeper"
	epochskeeper "github.com/NibiruChain/nibiru/v2/x/epochs/keeper"
	inflationkeeper "github.com/NibiruChain/nibiru/v2/x/mint/keeper"
	oraclekeeper "github.com/NibiruChain/nibiru/v2/x/oracle/keeper"
	sudokeeper "github.com/NibiruChain/nibiru/v2/x/sudo/keeper"
	tokenfactorykeeper "github.com/NibiruChain/nibiru/v2/x/tokenfactory/keeper"
)

type PublicKeepers struct {
	// AccountKeeper encodes/decodes accounts using the go-amino (binary) encoding/decoding library
	AccountKeeper authkeeper.AccountKeeper
	// BankKeeper defines a module interface that facilitates the transfer of coins between accounts
	BankKeeper    *evmstate.NibiruBankKeeper
	StakingKeeper *stakingkeeper.Keeper
	/* DistrKeeper is the keeper of the distribution store */
	DistrKeeper    distrkeeper.Keeper
	GovKeeper      *govkeeper.Keeper
	FeeGrantKeeper feegrantkeeper.Keeper
	UpgradeKeeper  *upgradekeeper.Keeper

	// ---------------
	// Nibiru keepers
	// ---------------
	EpochsKeeper       *epochskeeper.Keeper
	OracleKeeper       oraclekeeper.Keeper
	InflationKeeper    inflationkeeper.Keeper
	SudoKeeper         sudokeeper.Keeper
	DevGasKeeper       devgaskeeper.Keeper
	TokenFactoryKeeper tokenfactorykeeper.Keeper
	EvmKeeper          *evmstate.Keeper

	// ConsensusKeeper owns the x/consensus store, which baseapp uses as its
	// consensus param store, copies the params from the x-consensus contract
	// into it each block, and holds the chain commit wait for Nibiru BFT. A
	// pointer: it holds atomics shared with the engine.
	ConsensusKeeper *consensuskeeper.Keeper

	// WASM keepers
	WasmKeeper         wasmkeeper.Keeper
	WasmMsgHandlerArgs wasmext.MsgHandlerArgs
}
