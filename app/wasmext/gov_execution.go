package wasmext

import (
	"bytes"
	"encoding/base64"
	"encoding/json"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	govExecuteKey      = "gov_execute"
	pendingDispatchKey = "pending_dispatch_v1"
	maxGovMessages     = 8
	maxGovMessageBytes = 16 * 1024
	maxGovBatchBytes   = 80 * 1024
	// Allow base64 expansion and room for the canonical JSON object and type URL.
	maxPendingDispatchBytes = (maxGovBatchBytes+2)/3*4 + maxGovMessages*128 + 128
)

type govDispatchInProgress struct{}

type govMessenger struct {
	wasmkeeper.Messenger
	router        MessageRouter
	boundContract func(sdk.Context) sdk.AccAddress
	queryRaw      func(sdk.Context, sdk.AccAddress, []byte) []byte
}

// WrapGovExecution intercepts the governance custom message and delegates other messages to next.
func WrapGovExecution(
	next wasmkeeper.Messenger,
	router MessageRouter,
	boundContract func(sdk.Context) sdk.AccAddress,
	queryRaw func(sdk.Context, sdk.AccAddress, []byte) []byte,
) wasmkeeper.Messenger {
	return govMessenger{next, router, boundContract, queryRaw}
}

func (m govMessenger) DispatchMsg(
	ctx sdk.Context, contract sdk.AccAddress, ibcPort string, msg wvm.CosmosMsg,
) ([]sdk.Event, [][]byte, error) {
	var custom map[string]json.RawMessage
	if len(msg.Custom) == 0 || json.Unmarshal(msg.Custom, &custom) != nil {
		return m.Messenger.DispatchMsg(ctx, contract, ibcPort, msg)
	}
	execute, ok := custom[govExecuteKey]
	if !ok {
		return m.Messenger.DispatchMsg(ctx, contract, ibcPort, msg)
	}

	bound := m.boundContract(ctx)
	if !contract.Equals(bound) || len(bytes.Trim(bound, "\x00")) == 0 || sdk.VerifyAddressFormat(contract) != nil {
		return nil, nil, sdkerrors.ErrUnauthorized.Wrap("governance dispatch requires the bound contract")
	}
	if ctx.Value(govDispatchInProgress{}) != nil {
		return nil, nil, sdkerrors.ErrUnauthorized.Wrap("nested governance dispatch")
	}
	if msg.Bank != nil || msg.Distribution != nil || msg.Gov != nil || msg.IBC != nil ||
		msg.Staking != nil || msg.Stargate != nil || msg.Wasm != nil ||
		len(custom) != 1 || wasmtypes.ValidateContractJSON(msg.Custom) != nil {
		return nil, nil, sdkerrors.ErrInvalidRequest.Wrap("invalid gov_execute message")
	}
	fields, ok := govJSONObject(execute, "proposal_id")
	var proposalID uint64
	if !ok || json.Unmarshal(fields["proposal_id"], &proposalID) != nil || proposalID == 0 {
		return nil, nil, sdkerrors.ErrInvalidRequest.Wrap("invalid gov_execute proposal ID")
	}

	pending := m.queryRaw(ctx, contract, []byte(pendingDispatchKey))
	if len(pending) == 0 {
		return nil, nil, sdkerrors.ErrInvalidRequest.Wrap("no pending governance dispatch")
	}
	if len(pending) > maxPendingDispatchBytes || wasmtypes.ValidateContractJSON(pending) != nil {
		return nil, nil, sdkerrors.ErrInvalidRequest.Wrap("invalid pending governance dispatch")
	}
	fields, ok = govJSONObject(pending, "proposal_id", "msgs")
	var pendingID uint64
	if !ok || json.Unmarshal(fields["proposal_id"], &pendingID) != nil || pendingID != proposalID {
		return nil, nil, sdkerrors.ErrInvalidRequest.Wrap("pending governance dispatch does not match proposal ID")
	}
	var batch []json.RawMessage
	if json.Unmarshal(fields["msgs"], &batch) != nil || len(batch) == 0 || len(batch) > maxGovMessages {
		return nil, nil, sdkerrors.ErrInvalidRequest.Wrap("invalid governance dispatch batch size")
	}

	authority := authtypes.NewModuleAddress(govtypes.ModuleName)
	upgrades, err := decodeGovBatch(batch, authority.String())
	if err != nil {
		return nil, nil, err
	}

	// Nested SDK and Wasm calls inherit the guard. The caller's submessage cache owns rollback.
	ctx = ctx.WithValue(govDispatchInProgress{}, true)
	var events []sdk.Event
	var data [][]byte
	handler := SDKMessageHandler{router: m.router}
	for _, upgrade := range upgrades {
		result, err := handler.handleSdkMessage(ctx, authority, upgrade)
		if err != nil {
			return nil, nil, err
		}
		for _, event := range result.Events {
			events = append(events, sdk.Event(event))
		}
		data = append(data, result.Data)
	}
	return events, data, nil
}

func decodeGovBatch(batch []json.RawMessage, authority string) ([]*upgradetypes.MsgSoftwareUpgrade, error) {
	upgrades := make([]*upgradetypes.MsgSoftwareUpgrade, 0, len(batch))
	upgradeTypeURL := sdk.MsgTypeURL(&upgradetypes.MsgSoftwareUpgrade{})
	totalBytes := 0
	for _, entry := range batch {
		fields, ok := govJSONObject(entry, "type_url", "value")
		var typeURL string
		if !ok || json.Unmarshal(fields["type_url"], &typeURL) != nil || typeURL != upgradeTypeURL {
			return nil, sdkerrors.ErrInvalidRequest.Wrap("governance dispatch only accepts MsgSoftwareUpgrade")
		}
		var encoded string
		if len(fields["value"]) > base64.StdEncoding.EncodedLen(maxGovMessageBytes)+2 || json.Unmarshal(fields["value"], &encoded) != nil {
			return nil, sdkerrors.ErrInvalidRequest.Wrap("invalid governance dispatch message value")
		}
		value, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || len(value) == 0 || len(value) > maxGovMessageBytes {
			return nil, sdkerrors.ErrInvalidRequest.Wrap("invalid governance dispatch message value")
		}
		totalBytes += len(value)
		if totalBytes > maxGovBatchBytes {
			return nil, sdkerrors.ErrInvalidRequest.Wrap("governance dispatch exceeds 80 KiB aggregate limit")
		}
		var upgrade upgradetypes.MsgSoftwareUpgrade
		if err := upgrade.Unmarshal(value); err != nil {
			return nil, sdkerrors.ErrInvalidRequest.Wrap("invalid MsgSoftwareUpgrade protobuf")
		}
		if upgrade.Authority != "" && upgrade.Authority != authority {
			return nil, sdkerrors.ErrUnauthorized.Wrap("invalid software upgrade authority")
		}
		upgrade.Authority = authority
		upgrades = append(upgrades, &upgrade)
	}
	return upgrades, nil
}

// govJSONObject checks exact field names after the caller validates JSON and unique keys.
func govJSONObject(raw []byte, keys ...string) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != len(keys) {
		return nil, false
	}
	for _, key := range keys {
		if _, ok := fields[key]; !ok {
			return nil, false
		}
	}
	return fields, true
}
