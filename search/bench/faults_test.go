package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// The test binary doubles as searchbench, so check can start it as a candidate.
func TestMain(m *testing.M) {
	if os.Getenv("RUN_SEARCHBENCH") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

func freeAddress(t *testing.T) string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	return listener.Addr().String()
}

// checkServe runs check with a Go reference server as the candidate. It holds
// the whole chain from the start.
func checkServe(t *testing.T, faults, candidateSeed string) error {
	t.Setenv("RUN_SEARCHBENCH", "1")
	at := freeAddress(t)
	return check([]string{
		"-blocks", "120", "-live", "40", "-interval", "10ms", "-n", "50", "-seeds", "2", "-wait", "20s",
		"-listen", "127.0.0.1:0", "-url", "http://" + at, "-faults", faults, "--",
		os.Args[0], "serve", "-blocks", "120", "-listen", at, "-seed", candidateSeed,
	})
}

func TestCheckPassesAnEqualServerThroughFaults(t *testing.T) {
	require.NoError(t, checkServe(t, "kill,node,repeat,quiet", "1"))
}

func TestCheckFindsWrongAnswersWhileRunning(t *testing.T) {
	require.ErrorContains(t, checkServe(t, "kill", "2"), "wrong answer while running")
}

func TestFlakyListenerBreaksConnectionsAndReturns(t *testing.T) {
	l := newLink("127.0.0.1:0")
	require.NoError(t, l.up())
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })}
	ended := make(chan error, 1)
	go func() { ended <- server.Serve(l) }()

	idle, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	client := NewClient("http://" + l.Addr().String())
	_, err = client.Get("health", nil)
	require.NoError(t, err)

	l.down()
	require.NoError(t, idle.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = idle.Read(make([]byte, 1))
	require.Error(t, err)
	require.NotErrorIs(t, err, os.ErrDeadlineExceeded)
	_, err = client.Get("health", nil)
	require.Error(t, err)

	require.NoError(t, l.up())
	_, err = client.Get("health", nil)
	require.NoError(t, err)
	require.NoError(t, server.Close())
	require.Error(t, <-ended)
}

func TestPublishSendsStoredBlocksAgain(t *testing.T) {
	height := func(m pubsub.Message) int64 { return m.Data().(types.EventDataNewBlock).Block.Height }
	node := testNode(t, "", 10)
	blocks, err := node.bus.Subscribe(t.Context(), "test", types.EventQueryNewBlock, 10)
	require.NoError(t, err)
	require.NoError(t, node.Publish(3))
	node.silent = true
	require.NoError(t, node.Commit())
	node.silent = false
	require.NoError(t, node.Commit())
	require.EqualValues(t, 3, height(<-blocks.Out()))
	require.EqualValues(t, 13, height(<-blocks.Out()), "height 12 was silent")
}

func TestFillDiskRefusesLargeFileSystems(t *testing.T) {
	_, err := fillDisk(".")
	require.ErrorContains(t, err, "below 1 GiB")
}

func TestContains(t *testing.T) {
	outer := [][2]int64{{1, 5}, {8, 20}}
	require.True(t, contains(outer, [][2]int64{{2, 5}, {8, 9}}))
	require.True(t, contains(outer, nil))
	require.False(t, contains(outer, [][2]int64{{5, 8}}))
	require.False(t, contains(nil, outer))
}

func TestReadCountsOfTheRustService(t *testing.T) {
	const reply = `{"jsonrpc":"2.0","id":-1,"result":{"coverage":[],"keys_read":"191627"}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/coverage" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, reply)
	}))
	defer server.Close()
	counts, scannedOnly, ok := readCounts(server.URL)
	require.True(t, ok && scannedOnly)
	require.EqualValues(t, 191627, counts.Scanned)
}
