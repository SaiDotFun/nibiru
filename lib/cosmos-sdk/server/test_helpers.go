package server

import (
	"fmt"
	"strconv"

	cmtnet "github.com/NibiruChain/nibiru/v2/bft/libs/net"
)

// Get a free address for a test tendermint server
// protocol is either tcp, http, etc
func FreeTCPAddr() (addr, port string, err error) {
	portI, err := cmtnet.GetFreePort()
	if err != nil {
		return "", "", err
	}

	port = strconv.Itoa(portI)
	addr = fmt.Sprintf("tcp://0.0.0.0:%s", port)
	return
}
