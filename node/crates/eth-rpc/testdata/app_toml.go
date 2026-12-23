// Writes the `app.toml` of a new Go node, for `settings_test.rs`. From the root
// of the repository:
//
//	go run node/crates/eth-rpc/testdata/app_toml.go node/crates/eth-rpc/testdata/app.toml
package main

import (
	"os"

	srvconfig "github.com/NibiruChain/nibiru/v2/app/server/config"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/config"
)

func main() {
	template, defaults := srvconfig.AppConfig("unibi")
	config.SetConfigTemplate(template)
	config.WriteConfigFile(os.Args[1], defaults)
}
