package e2e

import (
	"testing"
)

func TestNetworksValidate(t *testing.T) {
	for _, file := range []string{"../networks/ci.toml", "../networks/long.toml"} {
		t.Run(file, func(t *testing.T) {
			m, err := LoadManifest(file)
			if err != nil {
				t.Fatal(err)
			}
			ifd, err := NewDockerInfrastructureData(m)
			if err != nil {
				t.Fatal(err)
			}
			_, err = NewTestnetFromManifest(m, file, ifd)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
