//go:build !linux

package flatshadow

import "os"

func adviseSequential(*os.File) {}
func discardTable(string)       {}
