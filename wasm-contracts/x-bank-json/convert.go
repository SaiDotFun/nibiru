// Package xbankjson converts x-bank's records from the Go bank store layout
// to the JSON layout in src/state.rs.
package xbankjson

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/big"
	"unicode/utf8"

	sdkmath "cosmossdk.io/math"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/bech32"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
)

const weiPrefix = 0x0f

// Records returns a sink for records in the Go store layout, as x-bank keeps
// them, that passes each one to out in the JSON layout. The records "policy"
// and "net_wei" are JSON in both layouts and pass through unchanged.
//
// It rejects whatever it cannot carry over exactly. It checks single records
// only: sums and the holder index are the caller's job.
func Records(out func(key, value []byte) error) func(key, value []byte) error {
	return func(key, value []byte) error {
		newKey, newValue, err := convert(key, value)
		if err != nil {
			return fmt.Errorf("bank record %x: %w", key, err)
		}
		return out(newKey, newValue)
	}
}

func convert(key, value []byte) (newKey, newValue []byte, err error) {
	switch string(key) {
	case "policy", "net_wei":
		return key, value, nil
	case "":
		return nil, nil, fmt.Errorf("empty key")
	}
	rest := key[1:]
	switch key[0] {
	case banktypes.SupplyKey[0]:
		newValue, err = amount(value)
		return mapKey("supply", rest), newValue, err

	case banktypes.DenomMetadataPrefix[0]:
		newValue, err = metadata(value)
		return mapKey("metadata", rest), newValue, err

	case banktypes.BalancesPrefix[0]:
		addr, denom, err := splitAddress(rest)
		if err != nil {
			return nil, nil, err
		}
		newValue, err = amount(value)
		return mapKey("balance", denom, addr), newValue, err

	case banktypes.DenomAddressPrefix[0]:
		denom, tail, found := bytes.Cut(rest, []byte{0})
		if !found {
			return nil, nil, fmt.Errorf("denom has no end")
		}
		addr, tail, err := splitAddress(tail)
		if err != nil {
			return nil, nil, err
		}
		if len(tail) != 0 {
			return nil, nil, fmt.Errorf("bytes after the address")
		}
		return mapKey("holder", addr, denom), []byte("{}"), nil

	case weiPrefix:
		text, found := bytes.CutSuffix(rest, []byte{0})
		if !found || len(value) != 32 {
			return nil, nil, fmt.Errorf("malformed wei remainder")
		}
		_, addr, err := bech32.DecodeAndConvert(string(text))
		if err != nil {
			return nil, nil, err
		}
		newValue, err = quote(sdkmath.NewIntFromBigInt(new(big.Int).SetBytes(value)))
		return mapKey("wei", addr), newValue, err
	}
	return nil, nil, fmt.Errorf("unknown prefix")
}

// mapKey builds a cw_state map key: every part before the last carries its
// length in two bytes.
func mapKey(name string, last []byte, parts ...[]byte) []byte {
	var key []byte
	for _, part := range append([][]byte{[]byte(name)}, parts...) {
		key = binary.BigEndian.AppendUint16(key, uint16(len(part)))
		key = append(key, part...)
	}
	return append(key, last...)
}

func splitAddress(bz []byte) (addr, rest []byte, err error) {
	if len(bz) == 0 || bz[0] == 0 || len(bz) < 1+int(bz[0]) {
		return nil, nil, fmt.Errorf("malformed address")
	}
	end := 1 + int(bz[0])
	return bz[1:end], bz[end:], nil
}

func amount(value []byte) ([]byte, error) {
	var i sdkmath.Int
	if err := i.Unmarshal(value); err != nil {
		return nil, err
	}
	return quote(i)
}

func quote(i sdkmath.Int) ([]byte, error) {
	if !i.IsPositive() {
		return nil, fmt.Errorf("stored amount %s is not positive", i)
	}
	return []byte(`"` + i.String() + `"`), nil
}

// The contract's own field names. The JSON tags of the protobuf types leave
// out empty fields, which the contract would refuse to read.
type denomMetadata struct {
	Description string      `json:"description"`
	DenomUnits  []denomUnit `json:"denom_units"`
	Base        string      `json:"base"`
	Display     string      `json:"display"`
	Name        string      `json:"name"`
	Symbol      string      `json:"symbol"`
	URI         string      `json:"uri"`
	URIHash     string      `json:"uri_hash"`
}

type denomUnit struct {
	Denom    string   `json:"denom"`
	Exponent uint32   `json:"exponent"`
	Aliases  []string `json:"aliases"`
}

func metadata(value []byte) ([]byte, error) {
	var md banktypes.Metadata
	if err := md.Unmarshal(value); err != nil {
		return nil, err
	}
	// encoding/json would replace invalid UTF-8 without an error.
	texts := []string{md.Description, md.Base, md.Display, md.Name, md.Symbol, md.URI, md.URIHash}
	for _, unit := range md.DenomUnits {
		texts = append(append(texts, unit.Denom), unit.Aliases...)
	}
	for _, text := range texts {
		if !utf8.ValidString(text) {
			return nil, fmt.Errorf("metadata text %q is not UTF-8", text)
		}
	}
	record := denomMetadata{
		Description: md.Description,
		DenomUnits:  make([]denomUnit, len(md.DenomUnits)),
		Base:        md.Base,
		Display:     md.Display,
		Name:        md.Name,
		Symbol:      md.Symbol,
		URI:         md.URI,
		URIHash:     md.URIHash,
	}
	for i, unit := range md.DenomUnits {
		// Not nil, which would become null.
		aliases := append([]string{}, unit.Aliases...)
		record.DenomUnits[i] = denomUnit{unit.Denom, unit.Exponent, aliases}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(record); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
