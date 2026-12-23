// Package vesting holds the vesting account types in types and exported.
// Nibiru runs no vesting module and mainnet has no vesting accounts. The app
// registers the types (app.RegisterRetiredTypes) so any message or account
// of these types still decodes, and the Go bank keeper still checks the
// VestingAccount interface.
package vesting
