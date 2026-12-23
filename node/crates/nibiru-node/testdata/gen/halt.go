package main

import (
	"encoding/json"
	"fmt"
	"os"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	upgrade "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// haltBlock is an empty block and the records it changed.
type haltBlock struct {
	Header  string             `json:"header"`
	Changes map[string]*string `json:"changes"`
}

type haltChain struct {
	// The records at height 1 that differ from the first chain's.
	Start  map[string]*string `json:"start"`
	Blocks []haltBlock        `json:"blocks"`
	// What the node says when it stops at the block after the last one.
	Error string `json:"error,omitempty"`
}

type haltFile struct {
	State  map[string]string `json:"state"` // at height 1
	Next   string            `json:"next"`  // the header of the block that needs the upgrade
	Halts  haltChain         `json:"halts"`
	Cancel haltChain         `json:"cancelled"`
}

// changes returns the records of after that differ from before, and the lost ones.
func changes(before, after map[string]string) map[string]*string {
	out := map[string]*string{}
	for k := range before {
		if _, ok := after[k]; !ok {
			out[k] = nil
		}
	}
	for k, v := range after {
		if old, ok := before[k]; !ok || old != v {
			out[k] = &v
		}
	}
	return out
}

// haltBlocks writes two chains on which governance schedules an upgrade that
// the node does not have. On the second one it cancels the upgrade.
func haltBlocks() {
	const height = 4
	out := haltFile{}
	gov := authtypes.NewModuleAddress("gov").String()
	chain := func(msgs ...sdk.Msg) (h haltChain) {
		c := must(testapp.NewHashChain(1))
		for _, msg := range msgs {
			must(c.App.MsgServiceRouter().Handler(msg)(c.Ctx(), msg))
		}
		commit := func() (failure string) {
			defer func() {
				if r := recover(); r != nil {
					failure = fmt.Sprint(r)
				}
			}()
			c.Commit() // Also begins the next block.
			return ""
		}
		committed := func() map[string]string { return dumpAt(c, c.App.NewContext(true, c.Ctx().BlockHeader())) }
		commit()
		last := committed()
		if out.State == nil {
			out.State = last
		}
		h.Start = changes(out.State, last)
		for i := 2; i <= height && h.Error == ""; i++ {
			header := b64(must(ptr(c.Ctx().BlockHeader()).Marshal()))
			h.Error = commit()
			now := committed()
			h.Blocks = append(h.Blocks, haltBlock{header, changes(last, now)})
			last = now
		}
		return h
	}
	plan := upgrade.Plan{Name: "v3", Height: height, Info: "<a & b>"}
	schedule := &upgrade.MsgSoftwareUpgrade{Authority: gov, Plan: plan}
	out.Halts = chain(schedule)
	out.Cancel = chain(schedule, &upgrade.MsgCancelUpgrade{Authority: gov})
	out.Next = out.Cancel.Blocks[len(out.Halts.Blocks)].Header
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", " ")
	if err := enc.Encode(out); err != nil {
		panic(err)
	}
}

func ptr[T any](v T) *T { return &v }
