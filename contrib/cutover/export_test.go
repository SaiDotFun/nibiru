package cutover_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/contrib/cutover"
	"github.com/NibiruChain/nibiru/v2/contrib/cutover/internal/fixture"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

func TestExportSnapshots(t *testing.T) {
	source := newSource(t)
	bank := source.GetStoreByName("bank").(types.KVStore)
	bank.Set([]byte{0x00, 0xff}, []byte("uncommitted"))

	for _, tc := range []struct {
		height  int64
		records string
	}{
		{1, `{"type":"header","version":1,"height":1,"stores":["bank","empty","wasm"]}
{"type":"entry","store":"bank","key":"AP8=","value":"/wA="}
{"type":"entry","store":"bank","key":"/w==","value":"AP8K"}
{"type":"entry","store":"wasm","key":"gA==","value":""}
`},
		{2, `{"type":"header","version":1,"height":2,"stores":["bank","empty","wasm"]}
{"type":"entry","store":"bank","key":"AP8=","value":"dXBkYXRlZA=="}
{"type":"entry","store":"wasm","key":"AQ==","value":"YWRkZWQ="}
{"type":"entry","store":"wasm","key":"gA==","value":""}
`},
	} {
		t.Run(fmt.Sprint(tc.height), func(t *testing.T) {
			names := []string{"wasm", "empty", "bank"}
			var got, repeat bytes.Buffer
			require.NoError(t, cutover.Export(&got, source, tc.height, names))
			require.Equal(t, []string{"wasm", "empty", "bank"}, names)
			require.NoError(t, cutover.Export(&repeat, source, tc.height, []string{"bank", "wasm", "empty"}))
			require.Equal(t, got.Bytes(), repeat.Bytes())

			sum := sha256.Sum256([]byte(tc.records))
			want := tc.records + fmt.Sprintf("{\"type\":\"footer\",\"entries\":3,\"sha256\":\"%x\"}\n", sum)
			require.Equal(t, want, got.String())

			if tc.height == 1 {
				dec := json.NewDecoder(&got)
				var header json.RawMessage
				require.NoError(t, dec.Decode(&header))

				var record struct {
					Store string
					Key   []byte
					Value []byte
				}
				require.NoError(t, dec.Decode(&record))
				require.Equal(t, "bank", record.Store)
				require.Equal(t, []byte{0x00, 0xff}, record.Key)
				require.Equal(t, []byte{0xff, 0x00}, record.Value)
			}
		})
	}
	require.Equal(t, []byte("uncommitted"), bank.Get([]byte{0x00, 0xff}))
	require.Equal(t, int64(2), source.LastCommitID().Version)
}

func TestExportSelectedEmptyStore(t *testing.T) {
	var got bytes.Buffer
	require.NoError(t, cutover.Export(&got, newSource(t), 1, []string{"empty"}))
	header := "{\"type\":\"header\",\"version\":1,\"height\":1,\"stores\":[\"empty\"]}\n"
	sum := sha256.Sum256([]byte(header))
	require.Equal(t, header+fmt.Sprintf("{\"type\":\"footer\",\"entries\":0,\"sha256\":\"%x\"}\n", sum), got.String())
}

func TestExportUnavailableHeight(t *testing.T) {
	source := newSource(t)
	require.NoError(t, source.PruneStores(false, []int64{1}))
	for _, height := range []int64{0, 1, 3} {
		var got bytes.Buffer
		require.Error(t, cutover.Export(&got, source, height, []string{"bank"}), "height %d", height)
		require.Empty(t, got.Bytes())
	}
}

func TestExportInvalidStores(t *testing.T) {
	source := newSource(t)
	for _, stores := range [][]string{nil, {"bank", "bank"}, {"bank", "missing"}, {""}, {"\xff"}} {
		var got bytes.Buffer
		require.Error(t, cutover.Export(&got, source, 1, stores), "stores %q", stores)
		require.Empty(t, got.Bytes())
	}
}

func TestExportWriteErrors(t *testing.T) {
	source := newSource(t)
	names := []string{"bank"}
	for _, stage := range []string{"header", "entry", "footer"} {
		t.Run(stage, func(t *testing.T) {
			writeErr := errors.New("failed to write")
			w := failOnRecord{stage, writeErr}
			err := cutover.Export(w, source, 1, names)
			require.ErrorIs(t, err, writeErr)
			require.ErrorContains(t, err, "write export "+stage)
		})
	}
	require.ErrorIs(t, cutover.Export(failOnRecord{"footer", nil}, source, 1, names), io.ErrShortWrite)
}

type failOnRecord struct {
	stage string
	err   error
}

func (w failOnRecord) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte(`{"type":"`+w.stage+`"`)) {
		return 0, w.err
	}
	return len(p), nil
}

func newSource(t *testing.T) *rootmulti.Store {
	t.Helper()
	db := dbm.NewMemDB()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	source, err := fixture.New(db)
	require.NoError(t, err)
	return source
}
