package nutil

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"time"
)

const (
	// LocalnetChainID is the chain id x/cli/localnet.sh starts.
	LocalnetChainID = "nibiru-localnet-0"

	localBlockchainStatusURL = "http://localhost:26657/status"
)

// EnsureLocalBlockchain verifies that a local nibid process is running and
// that the node at localhost:26657 is the localnet from x/cli/localnet.sh.
// Tests skip on its error, so another chain on that port never runs them.
func EnsureLocalBlockchain() error {
	cmd := exec.Command("pgrep", "-x", "nibid|nibiru")
	out, err := cmd.CombinedOutput()
	if err != nil || len(out) == 0 {
		return fmt.Errorf(`failed to run "pgrep -x nibid|nibiru" and parse PID; local network is not online: %w`, err)
	}
	return checkLocalBlockchainStatus(localBlockchainStatusURL)
}

// checkLocalBlockchainStatus reads the CometBFT /status at statusURL and
// requires the localnet chain id.
func checkLocalBlockchainStatus(statusURL string) error {
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(statusURL)
	if err != nil {
		return fmt.Errorf("failed to reach nibid at %s: %w", statusURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code from %s: %d", statusURL, resp.StatusCode)
	}

	var data struct {
		Result struct {
			NodeInfo struct {
				Network string `json:"network"`
			} `json:"node_info"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return fmt.Errorf("failed to decode /status response from %s: %w", statusURL, err)
	}

	if got := data.Result.NodeInfo.Network; got != LocalnetChainID {
		return fmt.Errorf(
			"the node at %s runs chain %q, not the localnet %q; stop it or start x/cli/localnet.sh",
			statusURL, got, LocalnetChainID,
		)
	}
	return nil
}
