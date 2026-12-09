package evmstate

import (
	"encoding/json"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/set"
)

func TestLogBudgetAcrossSnapshots(t *testing.T) {
	ctx := testutil.DefaultContext(sdk.NewKVStoreKey("kv"), sdk.NewTransientStoreKey("transient"))
	keeper := &Keeper{}
	keeper.SetLogLimit(func(sdk.Context) bool { return true })
	sdb := keeper.NewSDB(ctx, TxConfig{LogIndex: 7})
	sdb.AddLog(&gethcore.Log{Data: []byte("outer")})

	snapshot := sdb.Snapshot()
	sdb.AddLog(&gethcore.Log{Data: []byte("inner")})
	require.Equal(t, 2, sdb.localState.logCount)
	require.Equal(t, 10, sdb.localState.logDataBytes)
	sdb.RevertToSnapshot(snapshot)

	sdb.AddLog(&gethcore.Log{Data: []byte("done")})
	require.Equal(t, 9, sdb.localState.logDataBytes)
	logs := sdb.Logs()
	require.Len(t, logs, 2)
	require.Equal(t, uint(7), logs[0].Index)
	require.Equal(t, uint(8), logs[1].Index)
	require.Equal(t, []byte("done"), logs[1].Data)
	require.NoError(t, sdb.logLimitErr)
}

func TestLogBudgetBoundaries(t *testing.T) {
	ctx := testutil.DefaultContext(sdk.NewKVStoreKey("kv"), sdk.NewTransientStoreKey("transient"))

	t.Run("last log fits", func(t *testing.T) {
		keeper := &Keeper{}
		keeper.SetLogLimit(func(sdk.Context) bool { return true })
		sdb := keeper.NewSDB(ctx, TxConfig{})
		sdb.localState.logCount = maxLogsPerTx - 1
		sdb.AddLog(&gethcore.Log{Data: []byte("last")})
		require.NoError(t, sdb.logLimitErr)
		snapshot := sdb.Snapshot()

		sdb.AddLog(&gethcore.Log{})
		require.ErrorContains(t, sdb.logLimitErr, "number of logs")
		sdb.RevertToSnapshot(snapshot)
		require.ErrorContains(t, sdb.logLimitErr, "number of logs")
		require.Len(t, sdb.Logs(), 1)
	})

	t.Run("last payload bytes fit", func(t *testing.T) {
		keeper := &Keeper{}
		keeper.SetLogLimit(func(sdk.Context) bool { return true })
		sdb := keeper.NewSDB(ctx, TxConfig{})
		sdb.localState.logDataBytes = maxLogDataBytesPerTx - 2
		sdb.AddLog(&gethcore.Log{Data: []byte("ok")})
		require.NoError(t, sdb.logLimitErr)

		sdb.AddLog(&gethcore.Log{Data: []byte("extra")})
		require.ErrorContains(t, sdb.logLimitErr, "log data")
		require.Len(t, sdb.Logs(), 1)
	})

	t.Run("limit defaults to disabled", func(t *testing.T) {
		sdb := (&Keeper{}).NewSDB(ctx, TxConfig{})
		sdb.localState.logCount = maxLogsPerTx
		sdb.AddLog(&gethcore.Log{Data: []byte("legacy")})
		require.NoError(t, sdb.logLimitErr)
		require.Len(t, sdb.Logs(), 1)
	})
}

// TestAccessListMarshalJSON tests the JSON marshaling of access lists
func TestAccessListMarshalJSON(t *testing.T) {
	tests := []struct {
		name       string
		accessList accessList
		wantJSON   string
	}{
		{
			name:       "empty access list",
			accessList: make(accessList),
			wantJSON:   "{}",
		},
		{
			name: "single address with no slots",
			accessList: accessList{
				gethcommon.HexToAddress("0x1234567890123456789012345678901234567890"): set.New[gethcommon.Hash](),
			},
			wantJSON: `{"0x1234567890123456789012345678901234567890":null}`,
		},
		{
			name: "single address with multiple slots",
			accessList: accessList{
				gethcommon.HexToAddress("0x1234567890123456789012345678901234567890"): set.New(
					gethcommon.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000001"),
					gethcommon.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000002"),
				),
			},
			wantJSON: `{"0x1234567890123456789012345678901234567890":["0x0000000000000000000000000000000000000000000000000000000000000001","0x0000000000000000000000000000000000000000000000000000000000000002"]}`,
		},
	}

	gotLists := make([]accessList, len(tests))
	for idx, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			jsonData, err := tc.accessList.MarshalJSON()
			require.NoError(t, err)

			var got accessList
			err = json.Unmarshal(jsonData, &got)
			require.NoError(t, err, "expect unmarshaling to work for the marshaled data")
			gotLists[idx] = got

			var want accessList
			err = json.Unmarshal([]byte(tc.wantJSON), &want)
			require.NoError(t, err, "expect unmarshaling to work tc.wantJSON")

			isEqual, ineqReason := want.Equals(got)
			assert.Empty(t, ineqReason)
			require.Truef(t, isEqual,
				"want: %s,\n got: %s", tc.wantJSON, jsonData)
		})
	}

	t.Run("accestList.Equals works", func(t *testing.T) {
		isEqual, ineqReason := gotLists[1].Equals(gotLists[0])
		require.False(t, isEqual)
		require.Contains(t, ineqReason, "mismatch in number of keys")

		isEqual, ineqReason = gotLists[1].Equals(gotLists[2])
		require.False(t, isEqual)
		require.Contains(t, ineqReason, "slots mismatch")
	})
}

// TestAccessListUnmarshalJSON tests the JSON unmarshaling of access lists
func TestAccessListUnmarshalJSON(t *testing.T) {
	tests := []struct {
		name     string
		jsonData string
		wantErr  bool
	}{
		{
			name:     "empty JSON object",
			jsonData: "{}",
			wantErr:  false,
		},
		{
			name:     "single address with empty slots",
			jsonData: `{"0x1234567890123456789012345678901234567890":[]}`,
			wantErr:  false,
		},
		{
			name:     "single address with slots",
			jsonData: `{"0x1234567890123456789012345678901234567890":["0x0000000000000000000000000000000000000000000000000000000000000001","0x0000000000000000000000000000000000000000000000000000000000000002"]}`,
			wantErr:  false,
		},
		{
			name:     "invalid JSON",
			jsonData: `{"invalid": json}`,
			wantErr:  true,
		},
		{
			name:     "invalid address format",
			jsonData: `{"invalid_address": []}`,
			wantErr:  true,
		},
		{
			name:     "invalid hash format",
			jsonData: `{"0x1234567890123456789012345678901234567890": ["invalid_hash"]}`,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var al accessList
			err := json.Unmarshal([]byte(tt.jsonData), &al)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestAccessListRoundTrip tests marshaling and unmarshaling round trip
func TestAccessListRoundTrip(t *testing.T) {
	original := accessList{
		gethcommon.HexToAddress("0x1234567890123456789012345678901234567890"): set.New(
			gethcommon.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000001"),
			gethcommon.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000002"),
		),
		gethcommon.HexToAddress("0xabcdefabcdefabcdefabcdefabcdefabcdefabcd"): set.New(
			gethcommon.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000003"),
		),
	}

	// Marshal to JSON
	jsonData, err := original.MarshalJSON()
	require.NoError(t, err)

	// Unmarshal back
	var unmarshaled accessList
	err = json.Unmarshal(jsonData, &unmarshaled)
	require.NoError(t, err)

	// Should be equal
	require.Equal(t, original, unmarshaled)
}

// TestAccessListAddAddress tests the AddAddress method
func TestAccessListAddAddress(t *testing.T) {
	al := make(accessList)
	addr := gethcommon.HexToAddress("0x1234567890123456789012345678901234567890")

	// First addition should return true (address added)
	added := al.AddAddress(addr)
	require.True(t, added)
	require.True(t, al[addr] != nil)

	// Second addition should return false (address already present)
	added = al.AddAddress(addr)
	require.False(t, added)
}

// TestAccessListAddSlot tests the AddSlot method
func TestAccessListAddSlot(t *testing.T) {
	al := make(accessList)
	addr := gethcommon.HexToAddress("0x1234567890123456789012345678901234567890")
	slot := gethcommon.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000001")

	// Add slot to non-existent address
	addrChange, slotChange := al.AddSlot(addr, slot)
	require.True(t, addrChange) // address was added
	require.True(t, slotChange) // slot was added
	require.True(t, al[addr].Has(slot))

	// Add same slot again
	addrChange, slotChange = al.AddSlot(addr, slot)
	require.False(t, addrChange) // address already present
	require.False(t, slotChange) // slot already present

	// Add new slot to existing address
	newSlot := gethcommon.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000002")
	addrChange, slotChange = al.AddSlot(addr, newSlot)
	require.False(t, addrChange) // address already present
	require.True(t, slotChange)  // new slot added
	require.True(t, al[addr].Has(newSlot))
}
