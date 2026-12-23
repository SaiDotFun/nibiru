package types

import ()

const (
	// WasmModuleEventType is stored with any contract TX that returns non empty EventAttributes
	WasmModuleEventType = "wasm"
	// CustomContractEventPrefix contracts can create custom events. To not mix them with other system events they got the `wasm-` prefix.
	CustomContractEventPrefix = "wasm-"

	EventTypeStoreCode              = "store_code"
	EventTypeInstantiate            = "instantiate"
	EventTypeExecute                = "execute"
	EventTypeMigrate                = "migrate"
	EventTypePinCode                = "pin_code"
	EventTypeUnpinCode              = "unpin_code"
	EventTypeSudo                   = "sudo"
	EventTypeReply                  = "reply"
	EventTypeGovContractResult      = "gov_contract_result"
	EventTypeUpdateContractAdmin    = "update_contract_admin"
	EventTypeUpdateContractLabel    = "update_contract_label"
	EventTypeUpdateCodeAccessConfig = "update_code_access_config"
	EventTypePacketRecv             = "ibc_packet_received"
	// add new types to IsAcceptedEventOnRecvPacketErrorAck

	EventTypeWasmBlockHookSummary = "wasm_block_hook/summary"
)

// event attributes returned from contract execution
const (
	AttributeReservedPrefix = "_"

	AttributeKeyContractAddr          = "_contract_address"
	AttributeKeyCodeID                = "code_id"
	AttributeKeyChecksum              = "code_checksum"
	AttributeKeyResultDataHex         = "result"
	AttributeKeyRequiredCapability    = "required_capability"
	AttributeKeyNewAdmin              = "new_admin_address"
	AttributeKeyNewLabel              = "new_label"
	AttributeKeyCodePermission        = "code_permission"
	AttributeKeyAuthorizedAddresses   = "authorized_addresses"
	AttributeKeyAckSuccess            = "success"
	AttributeKeyAckError              = "error"
	AttributeKeyWasmBlockHook         = "hook"
	AttributeKeyWasmBlockHookError    = "error"
	AttributeKeyWasmBlockHookTotal    = "total"
	AttributeKeyWasmBlockHookFailures = "failures"
)

// WasmBlockHookPlanFailedEventType returns the event type emitted when a block
// hook cannot load its registry dispatch plan.
func WasmBlockHookPlanFailedEventType(hookKind string) string {
	return "wasm_block_hook/" + hookKind + "_failed"
}
