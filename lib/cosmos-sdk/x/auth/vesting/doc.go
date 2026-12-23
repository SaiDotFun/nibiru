// Package vesting holds the vesting account types in types and exported.
// Nibiru runs no vesting module and never registered these types, so a
// transaction or account using them fails to decode. The types remain only
// because the Go bank keeper still checks the VestingAccount interface.
package vesting
