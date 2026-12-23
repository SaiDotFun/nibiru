package e2e

import (
	"path/filepath"
	"testing"
)

// TestNetworksValidate loads every checked-in network and runs the same
// validation the runner does, so a manifest naming a removed database backend
// or other invalid setting fails here instead of in the Docker e2e job.
func TestNetworksValidate(t *testing.T) {
	files, err := filepath.Glob("../networks/*.toml")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no network manifests found")
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			m, err := LoadManifest(file)
			if err != nil {
				t.Fatal(err)
			}
			ifd, err := NewDockerInfrastructureData(m)
			if err != nil {
				t.Fatal(err)
			}
			testnet, err := NewTestnetFromManifest(m, file, ifd)
			if err != nil {
				t.Fatal(err)
			}
			if err := testnet.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
