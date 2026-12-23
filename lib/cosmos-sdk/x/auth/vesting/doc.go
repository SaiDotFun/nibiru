// Package vesting holds the vesting account types in types and exported.
// Nibiru runs no vesting module: it registers no vesting messages or account
// types, and mainnet has no vesting accounts. The types remain only because
// the Go bank keeper still checks for the VestingAccount interface.
package vesting
