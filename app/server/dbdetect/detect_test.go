package dbdetect

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

func writeLevel(t *testing.T, dir string, keys ...string) {
	db, err := leveldb.OpenFile(dir, nil)
	require.NoError(t, err)
	for _, key := range keys {
		require.NoError(t, db.Put([]byte(key), []byte("v"), nil))
	}
	// Move the log into tables, so that .ldb files exist when there is data.
	require.NoError(t, db.CompactRange(util.Range{}))
	require.NoError(t, db.Close())
}

func writePebble(t *testing.T, dir string, keys ...string) {
	db, err := pebble.Open(dir, &pebble.Options{Logger: quietLogger{}})
	require.NoError(t, err)
	for _, key := range keys {
		require.NoError(t, db.Set([]byte(key), []byte("v"), pebble.Sync))
	}
	require.NoError(t, db.Close())
}

func writeFiles(t *testing.T, files map[string]string) string {
	dir := t.TempDir()
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	return dir
}

func TestDetectEngine(t *testing.T) {
	level, bigLevel := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	writeLevel(t, level)
	writeLevel(t, bigLevel, "s/latest")
	ldb, err := filepath.Glob(filepath.Join(bigLevel, "*.ldb"))
	require.NoError(t, err)
	require.NotEmpty(t, ldb)
	peb := filepath.Join(t.TempDir(), "p")
	writePebble(t, peb)

	for name, tc := range map[string]struct {
		dir  string
		want Engine
		bad  bool
	}{
		"missing":        {dir: filepath.Join(t.TempDir(), "x")},
		"empty":          {dir: t.TempDir()},
		"only a lock":    {dir: writeFiles(t, map[string]string{"LOCK": ""})},
		"empty level":    {dir: level, want: GoLevelDB},
		"level":          {dir: bigLevel, want: GoLevelDB},
		"pebble":         {dir: peb, want: PebbleDB},
		"rocks":          {dir: writeFiles(t, map[string]string{"CURRENT": "MANIFEST-000005\n", "MANIFEST-000005": "", "OPTIONS-000007": "[Version]\n  rocksdb_version=8.1.1\n"}), want: RocksDB},
		"pebble and ldb": {dir: writeFiles(t, map[string]string{"OPTIONS-000007": "pebble_version=0.1", "000001.ldb": ""}), bad: true},
		"no manifest":    {dir: writeFiles(t, map[string]string{"000001.ldb": ""}), bad: true},
		"foreign files":  {dir: writeFiles(t, map[string]string{"KEYREGISTRY": ""}), bad: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := DetectEngine(tc.dir)
			if tc.bad {
				require.ErrorIs(t, err, ErrUnrecognized)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestDetectLayout(t *testing.T) {
	live := string(flat.LiveKey("bank", []byte("k")))
	for name, tc := range map[string]struct {
		keys []string
		want Layout
	}{
		"empty":   {nil, LayoutEmpty},
		"iavl":    {[]string{"s/latest", "s/k:bank/n1"}, LayoutIAVL},
		"flat":    {[]string{live}, LayoutFlat},
		"both":    {[]string{live, "s/latest"}, ""},
		"neither": {[]string{"zzz"}, ""},
	} {
		for engine, write := range map[string]func(*testing.T, string, ...string){
			"level": writeLevel, "pebble": writePebble,
		} {
			t.Run(name+"/"+engine, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "application.db")
				write(t, dir, tc.keys...)
				got, err := DetectLayout(dir)
				if tc.want == "" {
					require.ErrorIs(t, err, ErrUnrecognized)
					return
				}
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			})
		}
	}
	got, err := DetectLayout(filepath.Join(t.TempDir(), "missing"))
	require.NoError(t, err)
	require.Equal(t, LayoutEmpty, got)
}
