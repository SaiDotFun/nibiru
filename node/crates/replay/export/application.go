package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"slices"
	"sort"
	"sync"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/cosmos/gogoproto/proto"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/contrib/cutover"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// application is a Go app in memory. It listens to its own block phases and,
// while recording, keeps the writes of each.
type application struct {
	db     dbm.DB
	app    *app.NibiruApp
	server abci.Application
	stores []storetypes.StoreKey // persistent ones, by name

	recording bool
	// state holds every record by store. It is empty until the first capture.
	state map[string]map[string]string
	// phases are the writes since the last record.
	phases [][]byte
}

func newApplication(home, chainID string, db dbm.DB) *application {
	nibiru := app.NewNibiruApp(log.NewNopLogger(), db, nil, true,
		appOptions(home), baseapp.SetChainID(chainID))
	a := &application{db: db, app: nibiru, server: nibiru.ABCIServer(), state: map[string]map[string]string{}}
	for _, key := range nibiru.GetStoreKeys() {
		if _, ok := key.(*storetypes.KVStoreKey); ok {
			a.stores = append(a.stores, key)
			a.state[key.Name()] = map[string]string{}
		}
	}
	sort.Slice(a.stores, func(i, j int) bool { return a.stores[i].Name() < a.stores[j].Name() })
	nibiru.SetStreamingService(a)
	return a
}

// restart opens the application again on what it committed, as an upgrade does.
// It needs a copy of the home, because the old one still locks its Wasm code.
func (a *application) restart(oldHome, home, chainID string) (*application, error) {
	if err := os.CopyFS(home, os.DirFS(oldHome)); err != nil {
		return nil, err
	}
	next := newApplication(home, chainID, a.db)
	if !slices.Equal(next.storeNames(), a.storeNames()) {
		return nil, errors.New("the stores changed at the restart, which a trace cannot say")
	}
	next.state = a.state
	return next, nil
}

func (a *application) storeNames() []string {
	names := make([]string, len(a.stores))
	for i, key := range a.stores {
		names[i] = key.Name()
	}
	return names
}

// appOptions sets only the home directory, because node settings must not
// change block execution.
type appOptions string

func (home appOptions) Get(name string) any {
	if name == flags.FlagHome {
		return string(home)
	}
	return nil
}

// capture ends a phase: it encodes how the state differs from the last capture.
func (a *application) capture(ctx sdk.Context) {
	var out []byte
	for _, key := range a.stores {
		out = a.captureStore(out, key.Name(), ctx.MultiStore().GetKVStore(key))
	}
	a.phases = append(a.phases, out)
}

func (a *application) captureStore(out []byte, name string, store storetypes.KVStore) []byte {
	old, now := a.state[name], map[string]string{}
	var changed []string
	iter := store.Iterator(nil, nil)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		key, value := string(iter.Key()), string(iter.Value())
		now[key] = value
		if before, ok := old[key]; !ok || before != value {
			changed = append(changed, key)
		}
	}
	for key := range old {
		if _, ok := now[key]; !ok {
			changed = append(changed, key)
		}
	}
	sort.Strings(changed)
	for _, key := range changed {
		out = append(out, byte(len(name)))
		out = append(out, name...)
		out = appendBytes(out, key)
		if value, ok := now[key]; ok {
			out = appendBytes(append(out, 1), value)
		} else {
			out = append(out, 0)
		}
	}
	a.state[name] = now
	return out
}

func appendBytes(out []byte, s string) []byte {
	return append(binary.BigEndian.AppendUint32(out, uint32(len(s))), s...)
}

// record writes a request, the captured phases and the response.
func (a *application) record(w io.Writer, requestKind byte, request proto.Message, responseKind byte, response proto.Message) error {
	if err := writeMessage(w, requestKind, request); err != nil {
		return err
	}
	for i, writes := range a.phases {
		if len(writes) == 0 {
			continue
		}
		phase := binary.BigEndian.AppendUint32(nil, uint32(i))
		if err := writeFrame(w, 'W', append(phase, writes...)); err != nil {
			return err
		}
	}
	a.phases = nil
	return writeMessage(w, responseKind, response)
}

func writeMessage(w io.Writer, kind byte, message proto.Message) error {
	payload, err := proto.Marshal(message)
	if err != nil {
		return err
	}
	return writeFrame(w, kind, payload)
}

func writeFrame(w io.Writer, kind byte, payload []byte) error {
	head := binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(payload)))
	if _, err := w.Write(head); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// exportState writes the committed state at height and starts captures from it.
func (a *application) exportState(path string, height int64) (err error) {
	root, ok := a.app.CommitMultiStore().(*rootmulti.Store)
	if !ok {
		return errors.New("the application does not run on IAVL")
	}
	for _, key := range a.stores {
		a.captureStore(nil, key.Name(), root.GetKVStore(key))
	}
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return cutover.Export(file, root, height, a.storeNames())
}

// The rest implements baseapp.StreamingService.

func (a *application) listen(ctx context.Context) error {
	if a.recording {
		a.capture(sdk.UnwrapSDKContext(ctx))
	}
	return nil
}

func (a *application) ListenBeginBlock(ctx context.Context, _ sdk.RequestBeginBlock, _ sdk.ResponseBeginBlock) error {
	return a.listen(ctx)
}

func (a *application) ListenDeliverTx(ctx context.Context, _ sdk.RequestDeliverTx, _ abci.ExecTxResult) error {
	return a.listen(ctx)
}

func (a *application) ListenEndBlock(ctx context.Context, _ sdk.RequestEndBlock, _ sdk.ResponseEndBlock) error {
	return a.listen(ctx)
}

func (a *application) ListenCommit(context.Context, sdk.ResponseCommit) error { return nil }

func (a *application) Stream(*sync.WaitGroup) error { return nil }

func (a *application) Listeners() map[storetypes.StoreKey][]storetypes.WriteListener { return nil }

func (a *application) Close() error { return nil }
