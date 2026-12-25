package keeper

import (
	"encoding/json"
	"errors"

	"google.golang.org/protobuf/encoding/protowire"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
)

const (
	maxMultiQueries  = 256
	maxMultiResponse = 1 << 20
)

type multiQueryKey struct{}

// MultiQuerier exposes a single batch of allowlisted protobuf queries.
// The VM caps the full JSON request at 64 KiB.
func MultiQuerier(raw func(sdk.Context, *wvm.StargateQuery) ([]byte, error)) CustomQuerier {
	return func(ctx sdk.Context, request json.RawMessage) ([]byte, error) {
		// An allowlisted EVM route can call back into Wasm through a precompile.
		if ctx.Value(multiQueryKey{}) != nil {
			return nil, errors.New("nested query_multi is not allowed")
		}
		var batch struct {
			Queries []byte `json:"query_multi"`
		}
		if err := json.Unmarshal(request, &batch); err != nil || batch.Queries == nil {
			return NoCustomQuerier(ctx, request)
		}
		queries, err := decodeMultiQueries(batch.Queries)
		if err != nil {
			return nil, err
		}

		ctx = ctx.WithValue(multiQueryKey{}, true)
		var response []byte
		for i := range queries {
			// Discard each item's writes and events while sharing the outer gas meter.
			child, _ := ctx.CacheContext()
			value, err := raw(child, &queries[i])
			// Result oneof: bytes data = 1 (including empty), string error = 2.
			// Never expose arbitrary handler error text to the guest.
			field := protowire.Number(1)
			if err != nil {
				field, value = 2, []byte("query_failed")
				var unsupported wvm.UnsupportedRequest
				if errors.As(err, &unsupported) {
					value = []byte("unsupported")
				}
			}
			size := protowire.SizeTag(field) + protowire.SizeBytes(len(value))
			if len(response)+protowire.SizeTag(1)+protowire.SizeBytes(size) > maxMultiResponse {
				return nil, errors.New("query_multi response exceeds 1 MiB")
			}
			response = protowire.AppendTag(response, 1, protowire.BytesType)
			response = protowire.AppendVarint(response, uint64(size))
			response = protowire.AppendTag(response, field, protowire.BytesType)
			response = protowire.AppendBytes(response, value)
		}
		return response, nil
	}
}

// Decode repeated Query queries = 1 without allocating an unbounded slice.
// Query has the same wire layout as Any (string path = 1, bytes data = 2).
func decodeMultiQueries(data []byte) ([]wvm.StargateQuery, error) {
	var queries []wvm.StargateQuery
	for len(data) > 0 {
		if len(queries) == maxMultiQueries {
			return nil, errors.New("query_multi exceeds 256 items")
		}
		if data[0] != 0x0a {
			return nil, errors.New("invalid query_multi field")
		}
		item, n := protowire.ConsumeBytes(data[1:])
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		data = data[1+n:]
		var query wvm.StargateQuery
		for len(item) > 0 {
			value, m := protowire.ConsumeBytes(item[1:])
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			switch item[0] {
			case 0x0a:
				query.Path = string(value)
			case 0x12:
				query.Data = value
			default:
				return nil, errors.New("invalid query_multi item field")
			}
			item = item[1+m:]
		}
		queries = append(queries, query)
	}
	return queries, nil
}
