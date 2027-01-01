package app_test

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/transfer"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/migrations/legacytx"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// TestRetiredIBCTxsDecode decodes IBC transactions from Nibiru mainnet blocks
// with the CLI encoding config and with the running app's codec, as
// transaction queries do after IBC is removed.
func TestRetiredIBCTxsDecode(t *testing.T) {
	nibiru, _ := testapp.NewNibiruTestAppAndContext()
	for name, txConfig := range map[string]struct {
		decode func([]byte) error
		encode func([]byte) ([]byte, error)
	}{
		"cli": {
			decode: func(bz []byte) error { _, err := app.MakeEncodingConfig().TxConfig.TxDecoder()(bz); return err },
			encode: func(bz []byte) ([]byte, error) {
				cfg := app.MakeEncodingConfig().TxConfig
				tx, err := cfg.TxDecoder()(bz)
				if err != nil {
					return nil, err
				}
				return cfg.TxJSONEncoder()(tx)
			},
		},
		"app": {
			decode: func(bz []byte) error { _, err := nibiru.GetTxConfig().TxDecoder()(bz); return err },
			encode: func(bz []byte) ([]byte, error) {
				cfg := nibiru.GetTxConfig()
				tx, err := cfg.TxDecoder()(bz)
				if err != nil {
					return nil, err
				}
				return cfg.TxJSONEncoder()(tx)
			},
		},
	} {
		f, err := os.Open("ibclegacy/testdata/mainnet_txs.jsonl")
		require.NoError(t, err)
		scanner := bufio.NewScanner(f)
		scanner.Buffer(nil, 1<<20)
		n := 0
		for scanner.Scan() {
			var fx struct{ Action, Height, Tx string }
			require.NoError(t, json.Unmarshal(scanner.Bytes(), &fx))
			raw, err := base64.StdEncoding.DecodeString(fx.Tx)
			require.NoError(t, err)
			require.NoError(t, txConfig.decode(raw), "%s %s at %s", name, fx.Action, fx.Height)
			out, err := txConfig.encode(raw)
			require.NoError(t, err, "%s %s at %s", name, fx.Action, fx.Height)
			require.Contains(t, string(out), fx.Action)
			n++
		}
		require.NoError(t, scanner.Err())
		require.NoError(t, f.Close())
		require.Equal(t, 7, n, name)
	}
}

func TestRetiredIBCTransferAmino(t *testing.T) {
	// StdTx encoded with the old cosmos-sdk/MsgTransfer registration.
	raw, err := hex.DecodeString("282816a90a2591fd044c0a087472616e7366657212096368616e6e656c2d301a0a0a05756e696269120131")
	require.NoError(t, err)
	var tx legacytx.StdTx
	amino := app.MakeEncodingConfig().Amino
	require.NoError(t, amino.Unmarshal(raw, &tx))
	data, err := amino.MarshalJSON(tx)
	require.NoError(t, err)
	require.Contains(t, string(data), "cosmos-sdk/MsgTransfer")
	var decoded legacytx.StdTx
	require.NoError(t, amino.UnmarshalJSON(data, &decoded))
	require.Equal(t, tx, decoded)
	require.Len(t, tx.Msgs, 1)
	require.IsType(t, &transfer.MsgTransfer{}, tx.Msgs[0])
	msg := tx.Msgs[0].(*transfer.MsgTransfer)
	require.Equal(t, "channel-0", msg.SourceChannel)
	require.Error(t, msg.ValidateBasic())
}
