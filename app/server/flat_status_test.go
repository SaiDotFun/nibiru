package server

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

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
			if tc.prints { // a running node holds the lock of its copy
				db, err := pebble.Open(filepath.Join(data, "flat.db"), &pebble.Options{})
				require.NoError(t, err)
				defer db.Close()
			}
			cmd := nodeCommand(t, "flat-status", nil, nil)
			cmd.SetContext(context.WithValue(t.Context(), sdkserver.ServerContextKey, ctx))
			var out, info bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&info)

			err := cmd.RunE(cmd, nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, "ready to switch at height 100\n", info.String())
			}
			if !tc.prints {
				require.Empty(t, out.String())
				return
			}
			var got flatshadow.Status
			require.NoError(t, json.Unmarshal(out.Bytes(), &got))
			require.Equal(t, *tc.status, got)
		})
	}
}
