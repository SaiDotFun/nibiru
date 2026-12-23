package main

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	e2e "github.com/NibiruChain/nibiru/v2/bft/test/e2e/pkg"
	"github.com/NibiruChain/nibiru/v2/bft/test/e2e/pkg/infra/docker"
)

// Perturbs a running testnet.
func Perturb(ctx context.Context, testnet *e2e.Testnet) error {
	for _, node := range testnet.Nodes {
		for _, perturbation := range node.Perturbations {
			_, err := PerturbNode(ctx, node, perturbation)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// PerturbNode perturbs a node with a given perturbation, returning its status
// after recovering.
func PerturbNode(ctx context.Context, node *e2e.Node, perturbation e2e.Perturbation) (*rpctypes.ResultStatus, error) {
	testnet := node.Testnet
	name := node.Name
	upgraded := false
	if slices.Contains(node.Perturbations, e2e.PerturbationUpgrade) {
		out, err := docker.ExecComposeOutput(ctx, testnet.Dir, "ps", "-q", "--status", "running", node.Name+"_u")
		if err != nil {
			return nil, err
		}
		if len(out) > 0 {
			name = node.Name + "_u"
			upgraded = true
			logger.Info("perturb node", "msg",
				log.NewLazySprintf("Node %v already upgraded, operating on alternate container %v",
					node.Name, name))
		}
	}

	switch perturbation {
	case e2e.PerturbationDisconnect:
		logger.Info("perturb node", "msg", log.NewLazySprintf("Disconnecting node %v...", node.Name))
		if err := docker.Exec(context.Background(), "network", "disconnect", testnet.Name+"_"+testnet.Name, name); err != nil {
			return nil, err
		}
		time.Sleep(10 * time.Second)
		if err := docker.Exec(context.Background(), "network", "connect", testnet.Name+"_"+testnet.Name, name); err != nil {
			return nil, err
		}

	case e2e.PerturbationKill:
		logger.Info("perturb node", "msg", log.NewLazySprintf("Killing node %v...", node.Name))
		if err := docker.ExecCompose(context.Background(), testnet.Dir, "kill", "-s", "SIGKILL", name); err != nil {
			return nil, err
		}
		if err := docker.ExecCompose(context.Background(), testnet.Dir, "start", name); err != nil {
			return nil, err
		}

	case e2e.PerturbationPause:
		logger.Info("perturb node", "msg", log.NewLazySprintf("Pausing node %v...", node.Name))
		if err := docker.ExecCompose(context.Background(), testnet.Dir, "pause", name); err != nil {
			return nil, err
		}
		time.Sleep(10 * time.Second)
		if err := docker.ExecCompose(context.Background(), testnet.Dir, "unpause", name); err != nil {
			return nil, err
		}

	case e2e.PerturbationRestart:
		logger.Info("perturb node", "msg", log.NewLazySprintf("Restarting node %v...", node.Name))
		if err := docker.ExecCompose(context.Background(), testnet.Dir, "restart", name); err != nil {
			return nil, err
		}

	case e2e.PerturbationUpgrade:
		oldV := node.Version
		newV := node.Testnet.UpgradeVersion
		if upgraded {
			return nil, fmt.Errorf("node %v can't be upgraded twice from version '%v' to version '%v'",
				node.Name, oldV, newV)
		}
		if oldV == newV {
			logger.Info("perturb node", "msg",
				log.NewLazySprintf("Skipping upgrade of node %v to version '%v'; versions are equal.",
					node.Name, newV))
			break
		}
		logger.Info("perturb node", "msg",
			log.NewLazySprintf("Upgrading node %v from version '%v' to version '%v'...",
				node.Name, oldV, newV))

		if err := docker.ExecCompose(context.Background(), testnet.Dir, "stop", name); err != nil {
			return nil, err
		}
		time.Sleep(10 * time.Second)
		if err := docker.ExecCompose(context.Background(), testnet.Dir, "up", "-d", name+"_u"); err != nil {
			return nil, err
		}

	default:
		return nil, fmt.Errorf("unexpected perturbation %q", perturbation)
	}

	started := time.Now()
	if perturbation == e2e.PerturbationUpgrade && node.Version != testnet.UpgradeVersion {
		name += "_u"
	}
	status, err := waitForRecovery(ctx, node, name)
	if err != nil {
		return nil, fmt.Errorf("%s after %s: %w", name, perturbation, err)
	}
	logger.Info("Node recovered", "node", name, "height", status.SyncInfo.LatestBlockHeight, "elapsed", time.Since(started))
	return status, nil
}

func waitForRecovery(ctx context.Context, node *e2e.Node, service string) (*rpctypes.ResultStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	status, err := waitForNode(ctx, node, 0, 20*time.Second)
	if err != nil || node.Mode == e2e.ModeLight {
		return status, err
	}
	var seedAddress string
	if node.Mode == e2e.ModeSeed {
		// Seeds can disconnect immediately after exchanging addresses.
		out, err := docker.ExecComposeOutput(ctx, node.Testnet.Dir, "port", service, "26656")
		if err != nil {
			return nil, err
		}
		_, port, err := net.SplitHostPort(strings.TrimSpace(string(out)))
		if err != nil {
			return nil, err
		}
		seedAddress = net.JoinHostPort("127.0.0.1", port)
	}
	height := status.SyncInfo.LatestBlockHeight
	client, err := node.Client()
	if err != nil {
		return nil, err
	}
	timer := time.NewTicker(200 * time.Millisecond)
	defer timer.Stop()
	var peers int
	for {
		select {
		case <-ctx.Done():
			if seedAddress != "" {
				return nil, fmt.Errorf("seed P2P %s unavailable (last error %v): %w", seedAddress, err, ctx.Err())
			}
			return nil, fmt.Errorf("waiting for progress beyond %d and peers (last peer count %d, last RPC error %v): %w", height, peers, err, ctx.Err())
		case <-timer.C:
			info, rpcErr := client.NetInfo(ctx)
			err = rpcErr
			if err != nil {
				continue
			}
			peers = info.NPeers
			if seedAddress != "" {
				if !info.Listening {
					continue
				}
				var conn net.Conn
				conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", seedAddress)
				if err == nil {
					return status, conn.Close()
				}
				continue
			}

			status, err = client.Status(ctx)
			if err == nil && recovered(status, peers, len(node.Testnet.Nodes), height) {
				return status, nil
			}
		}
	}
}

func recovered(status *rpctypes.ResultStatus, peers, nodes int, height int64) bool {
	return (nodes == 1 || peers > 0) && !status.SyncInfo.CatchingUp && status.SyncInfo.LatestBlockHeight > height
}
