/*
Package feegrant keeps the types of the retired Cosmos SDK feegrant module:
messages, allowances and their protobuf definitions.

Nibiru no longer runs the module. It has no keeper, store, queries or message
handlers, and the fee ante handler rejects any transaction that names a fee
granter. The types stay registered so that transactions from before the
removal still decode.
*/
package feegrant
