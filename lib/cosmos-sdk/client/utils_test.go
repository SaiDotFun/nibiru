package client_test

import (
	"encoding/base64"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
)

// Responses print next_key in base64, and --page-key must accept that text.
func TestReadPageRequestPageKey(t *testing.T) {
	nextKey := []byte{0x14, 0xde, 0xc8, 0xc1, 0x00, 0xff}
	testCases := []struct {
		name    string
		pageKey string
		want    []byte
		wantErr string
	}{
		{name: "not set", want: []byte{}},
		{name: "as printed", pageKey: base64.StdEncoding.EncodeToString(nextKey), want: nextKey},
		{name: "not base64", pageKey: "%", wantErr: "--page-key must be the base64 next_key"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			flags.AddPaginationFlagsToCmd(cmd, "entries")
			require.NoError(t, cmd.Flags().Set(flags.FlagPageKey, tc.pageKey))

			// Reading twice must not decode twice.
			for range 2 {
				got, err := client.ReadPageRequest(cmd.Flags())
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					continue
				}
				require.NoError(t, err)
				require.Equal(t, tc.want, got.Key)
			}
		})
	}
}

func TestPaginate(t *testing.T) {
	testCases := []struct {
		name                           string
		numObjs, page, limit, defLimit int
		expectedStart, expectedEnd     int
	}{
		{
			"all objects in a single page",
			100, 1, 100, 100,
			0, 100,
		},
		{
			"page one of three",
			75, 1, 25, 100,
			0, 25,
		},
		{
			"page two of three",
			75, 2, 25, 100,
			25, 50,
		},
		{
			"page three of three",
			75, 3, 25, 100,
			50, 75,
		},
		{
			"end is greater than total number of objects",
			75, 2, 50, 100,
			50, 75,
		},
		{
			"fallback to default limit",
			75, 5, 0, 10,
			40, 50,
		},
		{
			"invalid start page",
			75, 4, 25, 100,
			-1, -1,
		},
		{
			"invalid zero start page",
			75, 0, 25, 100,
			-1, -1,
		},
		{
			"invalid negative start page",
			75, -1, 25, 100,
			-1, -1,
		},
		{
			"invalid default limit",
			75, 2, 0, -10,
			-1, -1,
		},
	}

	for i, tc := range testCases {
		i, tc := i, tc
		t.Run(tc.name, func(t *testing.T) {
			start, end := client.Paginate(tc.numObjs, tc.page, tc.limit, tc.defLimit)
			require.Equal(t, tc.expectedStart, start, "invalid result; test case #%d", i)
			require.Equal(t, tc.expectedEnd, end, "invalid result; test case #%d", i)
		})
	}
}
