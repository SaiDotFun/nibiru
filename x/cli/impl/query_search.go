package impl

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/validator"

	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex/kv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
)

//go:embed query_search.graphqls
var searchSchemaSource string

var searchSchema = gqlparser.MustLoadSchema(&ast.Source{Name: "query_search.graphqls", Input: searchSchemaSource})

const maxSearchDocumentSize = 1 << 20

func querySearchCmd(parent string) *cobra.Command {
	var gql, file, variables, operation string
	var showSchema bool
	cmd := &cobra.Command{
		Use:   "search",
		Short: "Search transactions and events or stream live events with GraphQL",
		Long: `Search indexed chain data or stream live events with GraphQL.
The GraphQL field txs returns one result per matching transaction.
The events field returns individual events, including begin-block and end-block events.
A document can request both fields. Use --file - to read from stdin.
Use --schema to see filters and result fields without contacting a node.
Use --node to select a node that supports structured search.
Querying events requires the node's event index.
A subscription prints one JSON object per frame until Ctrl-C.
For queries, the nodes selection becomes a top-level array.
Selected page metadata appears beside it, such as eventsNextCursor, eventsRange,
and txsTotalCount. Aliases change the corresponding output names.
Event objects list attributes in emitted order and show the first stored
value for each key. Search filters can match a later occurrence.
The txs field searches only indexed attributes.`,
		Example: fmt.Sprintf(`  # Get transaction hashes and result codes at block height 132.
  nibiru %[1]s search --gql '{
    txs(where: {height: {gte: 132, lte: 132}}) {
      nodes { hash code }
    }
  }'

  # Get transaction and end-block events and check indexed height coverage.
  nibiru %[1]s search --gql '{
    events(where: {height: {gte: 132, lte: 132}, phases: [TX, END_BLOCK]}) {
      nodes { phase txHash event }
      nextCursor
      coverage { minHeight maxHeight }
    }
  }'

  # Stream one trader's fills and a tick for every block.
  nibiru %[1]s search --gql 'subscription {
    events(any: [{type: "wasm-sai/perp/market_order_filled",
      attributes: [{key: "trader", eq: "nibi1..."}]}], blocks: true) {
      height time events { phase event }
    }
  }'

  nibiru %[1]s search --file search.graphql
  nibiru %[1]s search --schema`, parent),
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return err
			}
			// The root pre-run applies config values to flags. Decide from
			// the command-line flags before it runs.
			hasSearchFlag := false
			cmd.LocalNonPersistentFlags().VisitAll(func(flag *pflag.Flag) {
				hasSearchFlag = hasSearchFlag || flag.Changed
			})
			if !hasSearchFlag {
				return pflag.ErrHelp
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if showSchema {
				_, err := io.WriteString(cmd.OutOrStdout(), searchSchemaSource)
				return err
			}
			document := gql
			if cmd.Flags().Changed("file") {
				data, err := readSearchDocument(cmd, file)
				if err != nil {
					return err
				}
				document = string(data)
			}
			if strings.TrimSpace(document) == "" {
				return errors.New("provide a GraphQL document with --gql or --file, or use --schema")
			}
			if len(document) > maxSearchDocumentSize {
				return errors.New("GraphQL document exceeds 1 MiB")
			}
			op, bound, err := parseSearchOperation(document, variables, operation)
			if err != nil {
				return err
			}
			if op.Operation == ast.Subscription {
				return streamSearchEvents(cmd, op, bound)
			}
			clientCtx, err := client.GetClientQueryContext(cmd)
			if err != nil {
				return err
			}
			rpc, err := rpcclient.New(clientCtx.NodeURI)
			if err != nil {
				return err
			}
			data, err := executeSearchQuery(cmd.Context(), rpc, op, bound)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(data)
		},
	}
	cmd.Flags().String(flags.FlagNode, "tcp://localhost:26657", "BFT RPC endpoint")
	cmd.Flags().StringVar(&gql, "gql", "", "Inline GraphQL document")
	cmd.Flags().StringVar(&file, "file", "", "GraphQL document file, or - to read from stdin")
	cmd.Flags().StringVar(&variables, "variables", "{}", "GraphQL variables as a JSON object")
	cmd.Flags().StringVar(&operation, "operation", "", "Operation name for a document with several operations")
	cmd.Flags().BoolVar(&showSchema, "schema", false, "Print the GraphQL schema")
	cmd.MarkFlagsMutuallyExclusive("gql", "file", "schema")
	return cmd
}

func readSearchDocument(cmd *cobra.Command, file string) ([]byte, error) {
	reader := cmd.InOrStdin()
	if file != "-" {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		reader = f
	}
	return io.ReadAll(io.LimitReader(reader, maxSearchDocumentSize+1))
}

func parseSearchOperation(document, variables, operation string) (*ast.OperationDefinition, map[string]any, error) {
	doc, errs := gqlparser.LoadQuery(searchSchema, document)
	if len(errs) > 0 {
		return nil, nil, errs
	}

	op := doc.Operations.ForName(operation)
	if op == nil {
		if operation == "" {
			return nil, nil, errors.New("specify --operation when the document contains multiple operations")
		}
		return nil, nil, fmt.Errorf("GraphQL operation %q was not found", operation)
	}
	var input map[string]any
	dec := json.NewDecoder(strings.NewReader(variables))
	dec.UseNumber()
	if err := dec.Decode(&input); err != nil || input == nil {
		return nil, nil, errors.New("--variables must be a JSON object")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, nil, errors.New("--variables must contain one JSON object")
	}
	bound, err := validator.VariableValues(searchSchema, op, input)
	if err != nil {
		return nil, nil, err
	}
	return op, bound, nil
}

func executeSearchQuery(ctx context.Context, rpc rpcclient.Caller, op *ast.OperationDefinition, bound map[string]any) (map[string]any, error) {
	fields := searchFields(op.SelectionSet, "Query", bound)
	outputFields, err := planSearchOutput(fields, bound)
	if err != nil {
		return nil, err
	}

	data := make(map[string]any)
	for i, field := range fields {
		if field.Name == "__typename" {
			data[field.Alias] = "Query"
			continue
		}
		result, err := executeSearchField(ctx, rpc, field, bound)
		if err != nil {
			return nil, err
		}
		for _, output := range outputFields[i] {
			child := output.selection
			if child.Name == "__typename" {
				data[output.key] = field.Definition.Type.Name()
				continue
			}
			data[output.key] = projectSearchResult(result[child.Name], child.SelectionSet, child.Definition.Type.Name(), bound)
		}
	}
	return data, nil
}

type searchOutputField struct {
	key       string
	selection *ast.Field
}

// planSearchOutput catches collisions between flattened fields before any RPC call.
func planSearchOutput(fields []*ast.Field, vars map[string]any) ([][]searchOutputField, error) {
	pages := make([][]searchOutputField, len(fields))
	keys := make(map[string]struct{})
	for i, field := range fields {
		switch field.Name {
		case "txs", "events":
			for _, child := range searchFields(field.SelectionSet, field.Definition.Type.Name(), vars) {
				key := searchPageKey(field.Alias, child)
				pages[i] = append(pages[i], searchOutputField{key: key, selection: child})
			}
		case "__typename":
			pages[i] = []searchOutputField{{key: field.Alias}}
		default:
			return nil, fmt.Errorf("unsupported GraphQL field %q. Use --schema to inspect the schema", field.Name)
		}
		for _, output := range pages[i] {
			if _, exists := keys[output.key]; exists {
				return nil, fmt.Errorf("duplicate search output key %q. Change a GraphQL alias", output.key)
			}
			keys[output.key] = struct{}{}
		}
	}
	return pages, nil
}

func searchPageKey(prefix string, field *ast.Field) string {
	if field.Name == field.Alias {
		switch field.Name {
		case "nodes":
			return prefix
		case "coverage":
			return prefix + "Range"
		}
	}
	return prefix + strings.ToUpper(field.Alias[:1]) + field.Alias[1:]
}

// searchFields expands enabled fragments and merges field selections by their
// response names. The schema only uses concrete object types.
func searchFields(selections ast.SelectionSet, typ string, vars map[string]any) []*ast.Field {
	fields := make([]*ast.Field, 0, len(selections))
	byAlias := make(map[string]*ast.Field)
	var collect func(ast.SelectionSet)
	collect = func(set ast.SelectionSet) {
		for _, selection := range set {
			switch s := selection.(type) {
			case *ast.Field:
				if !searchIncludes(s.Directives, vars) {
					continue
				}
				if found := byAlias[s.Alias]; found != nil {
					found.SelectionSet = append(found.SelectionSet, s.SelectionSet...)
					continue
				}
				field := *s
				field.SelectionSet = append(ast.SelectionSet(nil), s.SelectionSet...)
				byAlias[s.Alias] = &field
				fields = append(fields, &field)
			case *ast.FragmentSpread:
				if s.Definition.TypeCondition == typ && searchIncludes(s.Directives, vars) {
					collect(s.Definition.SelectionSet)
				}
			case *ast.InlineFragment:
				if (s.TypeCondition == "" || s.TypeCondition == typ) && searchIncludes(s.Directives, vars) {
					collect(s.SelectionSet)
				}
			}
		}
	}
	collect(selections)
	return fields
}

func searchIncludes(directives ast.DirectiveList, vars map[string]any) bool {
	for _, d := range directives {
		switch d.Name {
		case "skip":
			if enabled, _ := d.ArgumentMap(vars)["if"].(bool); enabled {
				return false
			}
		case "include":
			if enabled, _ := d.ArgumentMap(vars)["if"].(bool); !enabled {
				return false
			}
		}
	}
	return true
}

func projectSearchResult(value any, selections ast.SelectionSet, typ string, vars map[string]any) any {
	switch v := value.(type) {
	case []map[string]any:
		rows := make([]any, 0, len(v))
		for _, row := range v {
			rows = append(rows, projectSearchResult(row, selections, typ, vars))
		}
		return rows
	case map[string]any:
		out := make(map[string]any)
		for _, field := range searchFields(selections, typ, vars) {
			if field.Name == "__typename" {
				out[field.Alias] = typ
				continue
			}
			out[field.Alias] = projectSearchResult(v[field.Name], field.SelectionSet, field.Definition.Type.Name(), vars)
		}
		return out
	default:
		return value
	}
}

// coerceSearchInput normalizes singleton lists, including the typed slices
// gqlparser produces when coercing top-level variables.
func coerceSearchInput(value any, typ *ast.Type) any {
	if value == nil {
		return nil
	}
	if typ.Elem != nil {
		list := reflect.ValueOf(value)
		if list.Kind() != reflect.Slice {
			return []any{coerceSearchInput(value, typ.Elem)}
		}
		coerced := make([]any, list.Len())
		for i := range coerced {
			coerced[i] = coerceSearchInput(list.Index(i).Interface(), typ.Elem)
		}
		return coerced
	}
	if input, ok := value.(map[string]any); ok && searchSchema.Types[typ.NamedType].Kind == ast.InputObject {
		coerced := make(map[string]any, len(input))
		for _, field := range searchSchema.Types[typ.NamedType].Fields {
			if val, provided := input[field.Name]; provided {
				coerced[field.Name] = coerceSearchInput(val, field.Type)
			}
		}
		return coerced
	}
	return value
}

type searchHeightInput struct {
	GTE int64
	LTE int64
}

type searchEventInput struct {
	Type       string
	Attributes []struct {
		Key          string
		Eq           *string
		JSONStringEq *string
		Exists       bool
	}
}

func (input searchEventInput) wireAttributes() []eventsearch.AttributeFilter {
	attrs := make([]eventsearch.AttributeFilter, 0, len(input.Attributes))
	for _, attr := range input.Attributes {
		attrs = append(attrs, eventsearch.AttributeFilter(attr))
	}
	return attrs
}

// searchFieldArguments is the error-returning equivalent of Field.ArgumentMap.
// In particular, parsing a custom scalar can fail after GraphQL validation.
func searchFieldArguments(field *ast.Field, vars map[string]any) (map[string]any, error) {
	args := make(map[string]any)
	for _, def := range field.Definition.Arguments {
		value := def.DefaultValue
		if given := field.Arguments.ForName(def.Name); given != nil {
			if given.Value.Kind != ast.Variable {
				value = given.Value
			} else if v, ok := vars[given.Value.Raw]; ok {
				args[def.Name] = coerceSearchInput(v, def.Type)
				continue
			}
		}
		if value != nil {
			v, err := value.Value(vars)
			if err != nil {
				return nil, fmt.Errorf("GraphQL argument %s: %w", def.Name, err)
			}
			args[def.Name] = coerceSearchInput(v, def.Type)
		}
	}
	return args, nil
}

func executeSearchField(ctx context.Context, rpc rpcclient.Caller, field *ast.Field, vars map[string]any) (map[string]any, error) {
	args, err := searchFieldArguments(field, vars)
	if err != nil {
		return nil, err
	}
	where, err := json.Marshal(args["where"])
	if err != nil {
		return nil, err
	}
	switch field.Name {
	case "txs":
		return querySearchTransactions(ctx, rpc, where, args)
	case "events":
		return querySearchEvents(ctx, rpc, where, args)
	default:
		return nil, fmt.Errorf("unsupported search field %q", field.Name)
	}
}

func querySearchTransactions(ctx context.Context, rpc rpcclient.Caller, where []byte, args map[string]any) (map[string]any, error) {
	var input struct {
		Height searchHeightInput
		Hash   string
		Events []searchEventInput
	}
	if err := json.Unmarshal(where, &input); err != nil {
		return nil, fmt.Errorf("invalid transaction filter: %w", err)
	}
	filter := kv.SearchFilter{MinHeight: input.Height.GTE, MaxHeight: input.Height.LTE, Hash: input.Hash}
	for _, event := range input.Events {
		filter.Events = append(filter.Events, kv.EventGroupFilter{Type: event.Type, Attributes: event.wireAttributes()})
	}
	params := map[string]any{"filter": filter}
	if err := copySearchIntParam(params, args, "first", "per_page"); err != nil {
		return nil, err
	}
	if err := copySearchIntParam(params, args, "page", "page"); err != nil {
		return nil, err
	}
	if order, ok := args["order"].(string); ok {
		params["order_by"] = strings.ToLower(order)
	}
	var result coretypes.ResultTxSearch
	if _, err := rpc.Call(ctx, "tx_search", params, &result); err != nil {
		return nil, err
	}

	nodes := make([]map[string]any, 0, len(result.Txs))
	for _, tx := range result.Txs {
		if tx == nil {
			return nil, errors.New("tx_search returned a null transaction")
		}
		events := make([]map[string]any, 0, len(tx.TxResult.Events))
		for _, event := range tx.TxResult.Events {
			attributes := eventsearch.AttributeObject(event.Attributes)
			events = append(events, map[string]any{
				"type": event.Type, "attributes": attributes,
				"event": map[string]eventsearch.OrderedAttributes{event.Type: attributes},
			})
		}
		nodes = append(nodes, map[string]any{
			"hash": tx.Hash.String(), "height": tx.Height, "index": tx.Index, "code": tx.TxResult.Code,
			"gasWanted": tx.TxResult.GasWanted, "gasUsed": tx.TxResult.GasUsed, "events": events,
		})
	}
	return map[string]any{"nodes": nodes, "totalCount": result.TotalCount}, nil
}

func querySearchEvents(ctx context.Context, rpc rpcclient.Caller, where []byte, args map[string]any) (map[string]any, error) {
	var input struct {
		Height searchHeightInput
		searchEventFilterInput
	}
	if err := json.Unmarshal(where, &input); err != nil {
		return nil, fmt.Errorf("invalid event filter: %w", err)
	}
	filter := input.wireFilter()
	filter.MinHeight, filter.MaxHeight = input.Height.GTE, input.Height.LTE
	params := map[string]any{"filter": filter}
	if err := copySearchIntParam(params, args, "first", "limit"); err != nil {
		return nil, err
	}
	if cursor, ok := args["after"].(string); ok {
		params["cursor"] = cursor
	}
	var result eventsearch.ObjectPage
	if _, err := rpc.Call(ctx, "event_search", params, &result); err != nil {
		return nil, err
	}

	nodes, err := searchEventRows(result.Events)
	if err != nil {
		return nil, fmt.Errorf("event_search %w", err)
	}
	coverage := make([]map[string]any, 0, len(result.Coverage))
	for _, interval := range result.Coverage {
		coverage = append(coverage, map[string]any{"minHeight": interval.MinHeight, "maxHeight": interval.MaxHeight})
	}
	var nextCursor any
	if result.NextCursor != "" {
		nextCursor = result.NextCursor
	}
	return map[string]any{"nodes": nodes, "nextCursor": nextCursor, "coverage": coverage}, nil
}

type searchEventFilterInput struct {
	Phases []string
	searchEventInput
}

func (input searchEventFilterInput) wireFilter() eventsearch.Filter {
	filter := eventsearch.Filter{Type: input.Type, Attributes: input.wireAttributes()}
	for _, phase := range input.Phases {
		filter.Phases = append(filter.Phases, strings.ToLower(phase))
	}
	return filter
}

func searchEventRows(events []eventsearch.ObjectEvent) ([]map[string]any, error) {
	rows := make([]map[string]any, 0, len(events))
	for _, event := range events {
		if len(event.Event) != 1 {
			return nil, errors.New("rows must contain one keyed event object")
		}
		for typ, attributes := range event.Event {
			rows = append(rows, map[string]any{
				"height": event.Height, "phase": strings.ToUpper(event.Phase), "txIndex": event.TxIndex,
				"txHash": optionalSearchString(event.TxHash), "eventIndex": event.EventIndex, "type": typ,
				"attributes": attributes, "event": event.Event,
			})
		}
	}
	return rows, nil
}

func optionalSearchString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func copySearchIntParam(params, args map[string]any, argument, parameter string) error {
	value := args[argument]
	if value == nil {
		return nil
	}
	// Enforce the GraphQL Int range even when variables arrive as JSON strings.
	number, err := strconv.ParseInt(fmt.Sprint(value), 10, 32)
	if err != nil || number < 1 {
		return fmt.Errorf("GraphQL argument %s must be a positive Int", argument)
	}
	params[parameter] = int(number)
	return nil
}
