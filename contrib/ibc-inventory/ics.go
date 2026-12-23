package main

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
)

// The ICS-20 and ICS-24 rules below are what the inventory needs from the
// IBC modules, so the tool keeps working after they are deleted.

var isValidID = regexp.MustCompile(`^[a-zA-Z0-9\.\_\+\-\#\[\]\<\>]+$`).MatchString

func validateID(id string, min, max int) error {
	switch {
	case strings.TrimSpace(id) == "":
		return fmt.Errorf("identifier cannot be blank")
	case len(id) < min || len(id) > max:
		return fmt.Errorf("identifier %s has invalid length %d, must be between %d and %d", id, len(id), min, max)
	case !isValidID(id):
		return fmt.Errorf("identifier %s contains invalid characters", id)
	}
	return nil
}

func validatePortID(id string) error    { return validateID(id, 2, 128) }
func validateChannelID(id string) error { return validateID(id, 8, 64) }

// DenomTrace is an ICS-20 denomination trace as the transfer module exports it.
type denomTrace struct {
	Path      string `json:"path"`
	BaseDenom string `json:"base_denom"`
}

// ibcDenom returns "ibc/" and the uppercase SHA-256 of path/base, or the base
// denom for a trace without a path.
func (t denomTrace) ibcDenom() string {
	if t.Path == "" {
		return t.BaseDenom
	}
	return fmt.Sprintf("ibc/%X", sha256.Sum256([]byte(t.Path+"/"+t.BaseDenom)))
}

func (t denomTrace) validate() error {
	if strings.TrimSpace(t.BaseDenom) == "" {
		return fmt.Errorf("base denomination cannot be blank")
	}
	if t.Path == "" {
		return nil
	}
	ids := strings.Split(t.Path, "/")
	if len(ids)%2 != 0 {
		return fmt.Errorf("trace path %s must come in port/channel pairs", t.Path)
	}
	for i := 0; i < len(ids); i += 2 {
		if err := validatePortID(ids[i]); err != nil {
			return fmt.Errorf("invalid port ID at position %d: %w", i, err)
		}
		if err := validateChannelID(ids[i+1]); err != nil {
			return fmt.Errorf("invalid channel ID at position %d: %w", i, err)
		}
	}
	return nil
}

func validateTraces(traces []denomTrace) error {
	seen := make(map[string]bool, len(traces))
	for i, trace := range traces {
		if err := trace.validate(); err != nil {
			return fmt.Errorf("failed denom trace %d validation: %w", i, err)
		}
		denom := trace.ibcDenom()
		if seen[denom] {
			return fmt.Errorf("duplicated denomination trace %s", denom)
		}
		seen[denom] = true
	}
	return nil
}

// escrowAddress derives the ICS-20 escrow account of a channel (ADR 028).
func escrowAddress(portID, channelID string) []byte {
	preImage := append([]byte("ics20-1\x00"), portID+"/"+channelID...)
	hash := sha256.Sum256(preImage)
	return hash[:20]
}
