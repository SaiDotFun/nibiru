//go:build pebbledb && nibiru_flat_staged

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func askStatus(t *testing.T, ctx *sdkserver.Context) (out, info string, err error) {
	t.Helper()
	cmd := nodeCommand(t, "flat-status", nil, nil)
	cmd.SetContext(context.WithValue(t.Context(), sdkserver.ServerContextKey, ctx))
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	err = cmd.RunE(cmd, nil)
	return stdout.String(), stderr.String(), err
}

func TestFlatStatus(t *testing.T) {
	now := time.Now().UTC()
	for name, tc := range map[string]struct {
		status  *flatshadow.Status
		prints  bool
		wantErr string
	}{
		"ready": {
			status: &flatshadow.Status{Time: now, SwitchHeight: 100, NodeHeight: 90, CopyHeight: 90, Ready: true},
			prints: true,
		},
		"not ready": {
			status:  &flatshadow.Status{Time: now, SwitchHeight: 100, NodeHeight: 90, Missing: "the flat copy is still being imported"},
			prints:  true,
			wantErr: "not ready to switch: the flat copy is still being imported",
		},
		"node stopped": {
			status:  &flatshadow.Status{Time: now.Add(-time.Hour), SwitchHeight: 100, Ready: true},
			wantErr: "the node is stopped",
		},
		"no status": {wantErr: "--" + flatshadow.SwitchFlag},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := sdkserver.NewDefaultContext()
			ctx.Config.SetRoot(t.TempDir())
			data := filepath.Join(ctx.Config.RootDir, "data")
			require.NoError(t, os.MkdirAll(data, 0o755))
			if tc.status != nil {
				raw, err := json.Marshal(tc.status)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(data, "flat-copy.status"), raw, 0o600))
			}
			out, info, err := askStatus(t, ctx)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, "ready to switch at height 100\n", info)
			}
			if !tc.prints {
				require.Empty(t, out)
				return
			}
			var got flatshadow.Status
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			require.Equal(t, *tc.status, got)
		})
	}
}

// The application commits and its copy follows, so application.db and flat.db are
// open and locked, as on a running node.
func TestFlatStatusOfARunningNode(t *testing.T) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Logger = log.NewNopLogger()
	ctx.Config.SetRoot(t.TempDir())
	data := filepath.Join(ctx.Config.RootDir, "data")
	require.NoError(t, os.MkdirAll(data, 0o755))
	db, err := dbm.NewDB("application", dbm.PebbleDBBackend, data)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	a := newAnyApp(ctx.Logger, db, nil, ctx.Viper).(flatApp)
	block := func() {
		h := a.base.LastBlockHeight() + 1
		header := tmproto.Header{Height: h, Time: time.Unix(h, 0).UTC(), AppHash: a.base.LastCommitID().Hash}
		if h > 1 {
			header.LastBlockId.Hash = []byte{byte(h - 1)}
		}
		a.base.BeginBlock(sdk.RequestBeginBlock{Header: header, Hash: []byte{byte(h)}})
		a.base.NewContext(false, header).KVStore(a.key).Set([]byte("height"), []byte{byte(h)})
		a.base.Commit()
	}
	block()
	node, err := flatshadow.Start(a, db, data, 100, ctx.Logger)
	require.NoError(t, err)
	defer func() { require.NoError(t, node.Stop()) }()

	require.Eventually(t, func() bool {
		_, _, err = askStatus(t, ctx)
		return err != nil && strings.HasPrefix(err.Error(), "not ready to switch: ")
	}, 20*time.Second, 50*time.Millisecond, "the copy is imported after the next block")
	block()
	block()
	// The node writes its status every 5 seconds.
	require.Eventually(t, func() bool {
		var info string
		_, info, err = askStatus(t, ctx)
		return err == nil && info == "ready to switch at height 100\n"
	}, time.Minute, 50*time.Millisecond)
}

func TestFlatStatusExpectedHeight(t *testing.T) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	data := filepath.Join(ctx.Config.RootDir, "data")
	require.NoError(t, os.MkdirAll(data, 0o755))
	status := flatshadow.Status{Time: time.Now().UTC(), Ready: true, SwitchHeight: 77, NodeHeight: 70, CopyHeight: 70}
	raw, err := json.Marshal(status)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(data, "flat-copy.status"), raw, 0o600))
	for _, tc := range []struct{ height, wantErr string }{
		{"76", "reports switch height 77, expected 76"},
		{"0", "must be positive"},
		{"-1", "must be positive"},
		{"77", ""},
	} {
		t.Run(tc.height, func(t *testing.T) {
			cmd := nodeCommand(t, "flat-status", nil, nil)
			cmd.SetContext(context.WithValue(t.Context(), sdkserver.ServerContextKey, ctx))
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			require.NoError(t, cmd.ParseFlags([]string{"--expect-height", tc.height}))
			err := cmd.RunE(cmd, nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, stdout.String())
				require.Empty(t, stderr.String())
				return
			}
			require.NoError(t, err)
			require.JSONEq(t, string(raw), stdout.String())
			require.Contains(t, stderr.String(), "ready to switch at height 77")
		})
	}
}
