// A Go remote signer for src/remote_test.rs: signer ADDRESS STATE_FILE. It
// runs until its standard input closes.
package main

import (
	"io"
	"os"
	"strings"
	"time"

	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
)

func main() {
	address, stateFile := os.Args[1], os.Args[2]
	dial := privval.DialTCPFn(address, 3*time.Second, ed25519.GenPrivKey())
	if path, ok := strings.CutPrefix(address, "unix://"); ok {
		dial = privval.DialUnixFn(path)
	}
	keyFile := stateFile + ".key"
	if _, err := os.Stat(keyFile); err != nil {
		privval.NewFilePV(ed25519.GenPrivKeyFromSecret([]byte("remote")), keyFile, stateFile).Save()
	}
	signer := privval.LoadFilePV(keyFile, stateFile)
	endpoint := privval.NewSignerDialerEndpoint(log.NewNopLogger(), dial,
		privval.SignerDialerEndpointConnRetries(1000))
	server := privval.NewSignerServer(endpoint, "remote-1", signer)
	if err := server.Start(); err != nil {
		panic(err)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}
