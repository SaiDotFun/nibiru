//go:build !nibiru_flat_upgrade

package server

import "github.com/spf13/cobra"

func addFlatFlags(*cobra.Command) {}
