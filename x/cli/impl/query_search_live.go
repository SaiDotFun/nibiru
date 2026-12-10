package impl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/vektah/gqlparser/v2/ast"

	cmtjson "github.com/NibiruChain/nibiru/v2/bft/libs/json"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
)

func searchLiveFilter(field *ast.Field, vars map[string]any) (eventsearch.LiveFilter, error) {
	args, err := searchFieldArguments(field, vars)
	if err != nil {
		return eventsearch.LiveFilter{}, err
	}
	raw, err := json.Marshal(args["any"])
	if err != nil {
		return eventsearch.LiveFilter{}, err
	}
	var entries []struct {
		Height json.RawMessage
		searchEventFilterInput
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return eventsearch.LiveFilter{}, fmt.Errorf("invalid live event filter: %w", err)
	}
	blocks, _ := args["blocks"].(bool)
	filter := eventsearch.LiveFilter{Blocks: blocks}
	for _, entry := range entries {
		if entry.Height != nil {
			return eventsearch.LiveFilter{}, errors.New("height bounds are not supported in live event filters")
		}
		filter.Any = append(filter.Any, entry.wireFilter())
	}
	raw, err = cmtjson.Marshal(filter)
	if err != nil {
		return eventsearch.LiveFilter{}, err
	}
	return eventsearch.ParseLiveFilter(raw)
}

func streamSearchEvents(cmd *cobra.Command, op *ast.OperationDefinition, vars map[string]any) error {
	fields := searchFields(op.SelectionSet, "Subscription", vars)
	if len(fields) != 1 || fields[0].Name != "events" {
		return errors.New("a subscription must select the events field")
	}
	field := fields[0]
	filter, err := searchLiveFilter(field, vars)
	if err != nil {
		return err
	}
	clientCtx, err := client.GetClientQueryContext(cmd)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()
	// A reconnect loses the subscription and any frames sent while disconnected.
	ws, err := rpcclient.NewWS(clientCtx.NodeURI, "/websocket",
		rpcclient.DisableReconnect(),
		rpcclient.InitialDialContext(ctx),
		rpcclient.WriteWait(2*time.Second),
		rpcclient.ReadWait(45*time.Second),
		rpcclient.PingPeriod(15*time.Second),
	)
	if err != nil {
		return err
	}
	if err := ws.Start(); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	defer func() { _ = ws.Stop() }()
	if err := ws.SubscribeFilter(ctx, filter); err != nil {
		return fmt.Errorf("subscribe to live events: %w", err)
	}

	out := cmd.OutOrStdout()
	var stdout *os.File
	if out == os.Stdout {
		stdout = os.Stdout
		if pipe := openLiveSearchStdoutPipe(stdout); pipe != nil {
			defer pipe.Close()
			stdout = pipe
		}
		out = stdout
	}
	encoder := json.NewEncoder(liveSearchWriter{ctx: ctx, out: out})
	key := filter.String()
	for {
		select {
		case <-ctx.Done():
			return unsubscribeSearchEvents(ws, filter)
		case response, ok := <-ws.ResponsesCh:
			if !ok {
				return errors.New("live event WebSocket closed")
			}
			if response.Error != nil {
				return response.Error
			}
			var frame coretypes.ResultFilteredEvents
			if err := cmtjson.Unmarshal(response.Result, &frame); err != nil {
				return fmt.Errorf("decode live event frame: %w", err)
			}
			if frame.Height == 0 {
				continue // The subscribe acknowledgment has no block height.
			}
			events, err := searchEventRows(frame.ObjectEvents())
			if err != nil {
				return fmt.Errorf("decode live event frame: %w", err)
			}
			row := map[string]any{
				"query": key, "height": frame.Height, "time": frame.Time,
				"txHash": optionalSearchString(frame.TxHash), "events": events,
			}
			projected := projectSearchResult(row, field.SelectionSet, field.Definition.Type.Name(), vars)
			// Keep at most one write in flight so a full pipe cannot delay unsubscribe.
			written := make(chan error, 1)
			go func() { written <- encoder.Encode(projected) }()
			select {
			case <-ctx.Done():
				if stdout != nil && stdout.SetWriteDeadline(time.Now()) == nil {
					<-written
					_ = stdout.SetWriteDeadline(time.Time{})
				}
				return unsubscribeSearchEvents(ws, filter)
			case err := <-written:
				if ctx.Err() != nil {
					return unsubscribeSearchEvents(ws, filter)
				}
				if err != nil {
					return err
				}
			}
		}
	}
}

func openLiveSearchStdoutPipe(stdout *os.File) *os.File {
	if runtime.GOOS != "linux" {
		return nil
	}
	info, err := stdout.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return nil
	}
	raw, err := stdout.SyscallConn()
	if err != nil {
		return nil
	}
	// Inherited stdout pipes can be blocking. Reopen with independent flags
	// so Go can poll the pipe and interrupt blocked writes with a deadline.
	var pipe *os.File
	_ = raw.Control(func(fd uintptr) {
		pipe, _ = os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", fd), os.O_WRONLY|syscall.O_NONBLOCK, 0)
	})
	return pipe
}

type liveSearchWriter struct {
	ctx context.Context
	out io.Writer
}

func (w liveSearchWriter) Write(data []byte) (int, error) {
	// Check at the write boundary in case cancellation raced with JSON encoding.
	// SetOut writers retain their deadlines. An in-flight write on caller-owned
	// output or stdout without deadline support can finish after return.
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.out.Write(data)
}

func unsubscribeSearchEvents(ws *rpcclient.WSClient, filter eventsearch.LiveFilter) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := ws.UnsubscribeFilter(ctx, filter); err != nil {
		return fmt.Errorf("unsubscribe from live events: %w", err)
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for unsubscribe acknowledgment: %w", ctx.Err())
		case response, ok := <-ws.ResponsesCh:
			if !ok {
				return errors.New("live event WebSocket closed before unsubscribe acknowledgment")
			}
			// The WS client gives subscribe ID 0 and unsubscribe ID 1.
			if response.ID == rpctypes.JSONRPCIntID(1) {
				if response.Error != nil {
					return response.Error
				}
				return nil
			}
		}
	}
}
