package impl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"

	cmtjson "github.com/NibiruChain/nibiru/v2/bft/libs/json"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
)

func TestSearchLiveFilterCoercion(t *testing.T) {
	op, vars, err := parseSearchOperation(`
		query History { events(where: {}) { nextCursor } }
		subscription Live($filters: [EventFilter!], $blocks: Boolean = true) {
			events(any: $filters, blocks: $blocks) { query height time txHash events { event } }
		}
	`, `{"filters":{"type":"wasm","phases":"END_BLOCK","attributes":{"key":"trader","jsonStringEq":"alice"}}}`, "Live")
	require.NoError(t, err)
	require.Equal(t, ast.Subscription, op.Operation)
	fields := searchFields(op.SelectionSet, "Subscription", vars)
	require.Len(t, fields, 1)
	filter, err := searchLiveFilter(fields[0], vars)
	require.NoError(t, err)
	raw, err := cmtjson.Marshal(filter)
	require.NoError(t, err)
	require.JSONEq(t, `{"blocks":true,"any":[{"type":"wasm","phases":["end_block"],"attributes":[{"key":"trader","json_string_eq":"alice"}]}]}`, string(raw))
}

func TestQuerySearchSubscriptionRejectsHeightsBeforeConnecting(t *testing.T) {
	for _, height := range []string{"{gte: 10}", "{lte: 0}", "{}", "null"} {
		t.Run(height, func(t *testing.T) {
			document := fmt.Sprintf(`subscription { events(any: {type: "wasm", height: %s}) { height } }`, height)
			out, err := callSearchCommand(t, document, "{}", "http://127.0.0.1:1")
			require.ErrorContains(t, err, "height bounds are not supported in live event filters")
			require.Empty(t, out)
		})
	}
}

func TestQuerySearchSubscription(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	serverErr := make(chan error, 1)
	var params string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		serverErr <- func() error {
			if req.URL.Path != "/rpc/websocket" {
				return fmt.Errorf("unexpected path %q", req.URL.Path)
			}
			upgrader := websocket.Upgrader{}
			ws, err := upgrader.Upgrade(w, req, nil)
			if err != nil {
				return err
			}
			defer ws.Close()
			if err := ws.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			var subscribe rpctypes.RPCRequest
			if err := ws.ReadJSON(&subscribe); err != nil {
				return err
			}
			if subscribe.Method != "subscribe" {
				return fmt.Errorf("expected subscribe, got %s", subscribe.Method)
			}
			params = string(subscribe.Params)
			for _, result := range []string{
				`{"query":"filter:{}"}`,
				`{"height":"12", "time":"2026-12-10T00:00:00Z"}`,
				`{"height":"12", "tx_hash":"AB", "events":[{"phase":"tx",
				  "tx_index":0,"event_index":1,"event":{"wasm":{"trader":"alice"}}}]}`,
			} {
				message := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, subscribe.ID, result)
				if err := ws.WriteMessage(websocket.TextMessage, []byte(message)); err != nil {
					return err
				}
			}
			var unsubscribe rpctypes.RPCRequest
			if err := ws.ReadJSON(&unsubscribe); err != nil {
				return err
			}
			if unsubscribe.Method != "unsubscribe" || !bytes.Equal(subscribe.Params, unsubscribe.Params) {
				return fmt.Errorf("expected unsubscribe with the same filter, got %s %s", unsubscribe.Method, unsubscribe.Params)
			}
			return ws.WriteJSON(rpctypes.NewRPCSuccessResponse(unsubscribe.ID, struct{}{}))
		}()
	}))
	defer server.Close()

	out := &cancelAfterFrames{cancel: cancel}
	cmd := QueryCmd()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(out)
	cmd.SetArgs([]string{"search", "--node", "ws" + strings.TrimPrefix(server.URL, "http") + "/rpc/", "--gql", `
		subscription Live($trader: String!) {
			events(blocks: true, any: {type: "wasm", phases: TX, attributes: {key: "trader", eq: $trader}}) {
				block: height time txHash events { height txHash phase eventIndex attributes }
			}
		}
	`, "--variables", `{"trader":"alice"}`})
	require.NoError(t, cmd.ExecuteContext(ctx))
	require.NoError(t, <-serverErr)
	require.JSONEq(t, `{"filter":{"blocks":true,"any":[{"type":"wasm","phases":["tx"],"attributes":[{"key":"trader","eq":"alice"}]}]}}`, params)
	lines := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
	require.Len(t, lines, 2)
	require.JSONEq(t, `{"block":12,"time":"2026-12-10T00:00:00Z","txHash":null,"events":[]}`, string(lines[0]))
	require.JSONEq(t, `{"block":12,"time":null,"txHash":"AB","events":[{"height":12,"txHash":"AB","phase":"TX","eventIndex":1,"attributes":{"trader":"alice"}}]}`, string(lines[1]))
}

func TestQuerySearchSubscriptionReportsDisconnect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		upgrader := websocket.Upgrader{}
		ws, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		var subscribe rpctypes.RPCRequest
		if err := ws.ReadJSON(&subscribe); err == nil {
			_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := QueryCmd()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"search", "--node", server.URL, "--gql", "subscription { events(blocks: true) { height } }"})
	require.ErrorContains(t, cmd.ExecuteContext(ctx), "live event WebSocket closed")
	require.NoError(t, ctx.Err())
}

func TestQuerySearchSubscriptionCancelsStalledHandshake(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		close(started)
		select {
		case <-req.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := QueryCmd()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"search", "--node", server.URL, "--gql", "subscription { events(blocks: true) { height } }"})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("WebSocket upgrade request did not reach the server")
	}
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("WebSocket upgrade did not stop after cancellation")
	}
}

func testSearchOutputServer(t *testing.T, frames ...string) (string, <-chan error) {
	t.Helper()
	serverErr := make(chan error, 1)
	var connected atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// The client can retry after the first connection closes during cleanup.
		if !connected.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		serverErr <- func() error {
			upgrader := websocket.Upgrader{}
			conn, err := upgrader.Upgrade(w, req, nil)
			if err != nil {
				return err
			}
			defer conn.Close()
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			var subscribe rpctypes.RPCRequest
			if err := conn.ReadJSON(&subscribe); err != nil {
				return err
			}
			for _, result := range frames {
				frame := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, subscribe.ID, result)
				if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
					return err
				}
			}
			var unsubscribe rpctypes.RPCRequest
			if err := conn.ReadJSON(&unsubscribe); err != nil {
				return err
			}
			if unsubscribe.Method != "unsubscribe" || !bytes.Equal(subscribe.Params, unsubscribe.Params) {
				return fmt.Errorf("expected unsubscribe with the same filter, got %s %s", unsubscribe.Method, unsubscribe.Params)
			}
			return conn.WriteJSON(rpctypes.NewRPCSuccessResponse(unsubscribe.ID, struct{}{}))
		}()
	}))
	t.Cleanup(server.Close)
	return server.URL, serverErr
}

func TestQuerySearchSubscriptionUnsubscribesWithBlockedOutput(t *testing.T) {
	node, serverErr := testSearchOutputServer(t, `{"height":"12","events":[]}`, `{"height":"13","events":[]}`)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	out := &blockedSearchOutput{writer: writer, writing: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := QueryCmd()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(out)
	cmd.SetArgs([]string{"search", "--node", node, "--gql", "subscription { events(blocks: true) { height } }"})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	select {
	case <-out.writing:
	case <-time.After(3 * time.Second):
		t.Fatal("CLI never attempted to write a frame")
	}
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("CLI did not unsubscribe while output was blocked")
	}
	require.NoError(t, <-serverErr)

	// Resume the reader only after ExecuteContext returns. The in-flight write
	// can finish. Any second write would fail by closing out.writing again.
	want := []byte("{\"height\":12}\n")
	got := make([]byte, len(want))
	_, err := io.ReadFull(reader, got)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestQuerySearchSubscriptionStopsBlockedStdout(t *testing.T) {
	value := strings.Repeat("x", 2<<20)
	result := fmt.Sprintf(`{"height":"12","events":[{"event":{"test":{"value":%q}}}]}`, value)
	node, serverErr := testSearchOutputServer(t, result)
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer reader.Close()
	defer writer.Close()
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(5*time.Second)))
	stdout := os.Stdout
	os.Stdout = writer
	defer func() { os.Stdout = stdout }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := QueryCmd()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"search", "--node", node, "--gql",
		"subscription { events(blocks: true) { events { attributes } } }"})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	// Read just enough to prove that the oversized frame is inside Write.
	// Pause the reader until the command returns.
	first := make([]byte, 1)
	_, err = io.ReadFull(reader, first)
	require.NoError(t, err)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("CLI did not stop the blocked file write")
	}
	require.NoError(t, <-serverErr)

	// Reuse the pipe before resuming the reader. A surviving frame writer
	// would finish the entire frame before the caller's write could proceed.
	const marker = "caller output"
	reused := make(chan error, 1)
	go func() {
		_, err := io.WriteString(writer, marker)
		_ = writer.Close()
		reused <- err
	}()
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, <-reused)
	output := string(first) + string(rest)
	require.True(t, strings.HasSuffix(output, marker))
	partial := strings.TrimSuffix(output, marker)
	frame := fmt.Sprintf(`{"events":[{"attributes":{"value":%q}}]}`+"\n", value)
	require.Less(t, len(partial), len(frame))
	require.True(t, strings.HasPrefix(frame, partial))
}

func TestQuerySearchSubscriptionPreservesCallerWriteDeadline(t *testing.T) {
	value := strings.Repeat("x", 2<<20)
	node, serverErr := testSearchOutputServer(t, fmt.Sprintf(`{"height":"12","events":[{"event":{"test":{"value":%q}}}]}`, value))
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer reader.Close()
	defer writer.Close()
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(5*time.Second)))
	deadline := time.Now().Add(3 * time.Second)
	require.NoError(t, writer.SetWriteDeadline(deadline))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := QueryCmd()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(writer)
	cmd.SetArgs([]string{"search", "--node", node, "--gql",
		"subscription { events(blocks: true) { events { attributes } } }"})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	// The frame has entered Write. Keep the reader paused while the command
	// returns and while a second write waits on the original deadline.
	_, err = io.ReadFull(reader, make([]byte, 1))
	require.NoError(t, err)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
		require.True(t, time.Now().Before(deadline), "command waited for the caller's deadline")
	case <-time.After(3 * time.Second):
		t.Fatal("command did not return with caller output paused")
	}
	require.NoError(t, <-serverErr)

	type writeResult struct {
		err error
		at  time.Time
	}
	reused := make(chan writeResult, 1)
	go func() {
		_, err := io.WriteString(writer, "caller output")
		reused <- writeResult{err: err, at: time.Now()}
	}()
	select {
	case result := <-reused:
		require.ErrorIs(t, result.err, os.ErrDeadlineExceeded)
		require.False(t, result.at.Before(deadline), "command shortened the caller's deadline")
	case <-time.After(4 * time.Second):
		t.Fatal("caller write blocked after its preset deadline")
	}
}

func TestLiveSearchInheritedStdoutPipeSupportsDeadlines(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux procfs")
	}
	const childEnv = "NIBIRU_TEST_LIVE_STDOUT_PIPE"
	if os.Getenv(childEnv) == "1" {
		pipe := openLiveSearchStdoutPipe(os.Stdout)
		require.NotNil(t, pipe)
		defer pipe.Close()
		require.NoError(t, pipe.SetWriteDeadline(time.Now()))
		_, err := pipe.Write([]byte("unexpected output"))
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		return
	}
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer reader.Close()
	defer writer.Close()
	var stderr bytes.Buffer
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLiveSearchInheritedStdoutPipeSupportsDeadlines$")
	child.Env = append(os.Environ(), childEnv+"=1")
	child.Stdout, child.Stderr = writer, &stderr
	require.NoError(t, child.Run(), stderr.String())
}

func TestLiveSearchWriterSkipsFrameEncodedAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	resume := make(chan struct{})
	var out bytes.Buffer
	encoder := json.NewEncoder(liveSearchWriter{ctx: ctx, out: &out})
	encoded := make(chan error, 1)
	go func() {
		encoded <- encoder.Encode(searchFrameMarshaler(func() ([]byte, error) {
			close(started)
			<-resume
			return []byte(`{"height":13}`), nil
		}))
	}()
	<-started
	cancel()
	close(resume)
	require.ErrorIs(t, <-encoded, context.Canceled)
	require.Empty(t, out.String())
}

type searchFrameMarshaler func() ([]byte, error)

func (encode searchFrameMarshaler) MarshalJSON() ([]byte, error) { return encode() }

type blockedSearchOutput struct {
	writer  io.Writer
	writing chan struct{}
}

func (w *blockedSearchOutput) Write(data []byte) (int, error) {
	close(w.writing)
	return w.writer.Write(data)
}

type cancelAfterFrames struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelAfterFrames) Write(data []byte) (int, error) {
	n, err := w.Buffer.Write(data)
	if bytes.Count(w.Bytes(), []byte("\n")) == 2 {
		w.cancel()
	}
	return n, err
}
