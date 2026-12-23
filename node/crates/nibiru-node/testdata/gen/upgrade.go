package main

import (
	"fmt"
	"time"

	sdkioerrors "cosmossdk.io/errors"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	upgrade "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

type upgradeMessage struct {
	Msg   string `json:"msg"` // protobuf Any
	Error string `json:"error,omitempty"`
	Gas   uint64 `json:"gas"`
	// Each event as its type and then its keys and values.
	Events [][]string `json:"events"`
	// The records of x/upgrade and x/wasm that differ from State afterwards.
	Changes map[string]*string `json:"changes"`
}

func (out *file) upgradeMessages(c *testapp.HashChain) {
	state, _ := c.Ctx().CacheContext()
	state.KVStore(c.App.GetKey("upgrade")).Set([]byte{5}, []byte("{}")) // a failed selection
	run := func(msg codec.ProtoMarshaler) {
		m := upgradeMessage{Msg: b64(must(must(codectypes.NewAnyWithValue(msg)).Marshal())), Events: [][]string{}}
		branch, write := state.CacheContext()
		branch = branch.WithGasMeter(sdk.NewGasMeter(10_000_000))
		res, err := c.App.MsgServiceRouter().Handler(msg.(sdk.Msg))(branch, msg.(sdk.Msg))
		m.Gas = branch.GasMeter().GasConsumed()
		if err != nil {
			codespace, code, text := sdkioerrors.ABCIInfo(err, false)
			m.Error = fmt.Sprintf("%s/%d: %s", codespace, code, text)
		} else {
			write()
			for _, event := range res.Events {
				row := []string{event.Type}
				for _, a := range event.Attributes {
					row = append(row, a.Key, a.Value)
				}
				m.Events = append(m.Events, row)
			}
		}
		m.Changes = map[string]*string{}
		seen := map[string]bool{}
		for _, name := range []string{"upgrade", "wasm"} {
			it := state.KVStore(c.App.GetKey(name)).Iterator(nil, nil)
			for ; it.Valid(); it.Next() {
				key, value := name+"/"+b64(it.Key()), b64(it.Value())
				seen[key] = true
				if out.State[key] != value {
					m.Changes[key] = &value
				}
			}
			_ = it.Close()
		}
		for key := range out.State {
			if name := key[:5]; (name == "upgra" || name == "wasm/") && !seen[key] {
				m.Changes[key] = nil
			}
		}
		out.Upgrades = append(out.Upgrades, m)
	}
	gov := authtypes.NewModuleAddress("gov").String()
	schedule := func(authority string, plan upgrade.Plan) {
		run(&upgrade.MsgSoftwareUpgrade{Authority: authority, Plan: plan})
	}
	schedule(gov, upgrade.Plan{Name: "v3", Height: 1_000, Info: "<a & b>"})
	schedule(c.Addr(0).String(), upgrade.Plan{Name: "v4", Height: 2_000})
	schedule(gov, upgrade.Plan{Name: "v4", Height: 1})
	schedule(gov, upgrade.Plan{Name: "v5", Time: state.BlockTime().Add(time.Hour)})
	schedule(gov, upgrade.Plan{Name: "v6", Time: time.Unix(-1, 0)})
	schedule(gov, upgrade.Plan{Name: "v7", Height: 3_000})
	run(&upgrade.MsgCancelUpgrade{Authority: gov})
	run(&upgrade.MsgCancelUpgrade{Authority: gov})
}
