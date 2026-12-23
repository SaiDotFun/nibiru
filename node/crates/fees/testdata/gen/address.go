package main

import (
	"bytes"
	"encoding/hex"
	"math/rand"
	"strings"

	"github.com/cosmos/btcutil/bech32"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// addressText is a text and the address Go reads from it, or nil.
type addressText struct {
	Text string  `json:"text"`
	Hex  *string `json:"hex"`
}

// addressTexts returns the chosen texts, or n random ones when n is not zero.
func addressTexts(n int, seed int64) (out []addressText) {
	add := func(text string) {
		item := addressText{Text: text}
		if addr, err := sdk.AccAddressFromBech32(text); err == nil {
			s := hex.EncodeToString(addr)
			item.Hex = &s
		}
		out = append(out, item)
	}
	// Five-bit groups, which need not come from whole bytes.
	encode := func(prefix string, groups []byte) string {
		text, err := bech32.Encode(prefix, groups)
		if err != nil {
			panic(err)
		}
		return text
	}
	if n == 0 {
		good := sdk.AccAddress(bytes.Repeat([]byte{7}, 20)).String()
		for _, text := range []string{
			"", " ", good, strings.ToUpper(good), " " + good, good + " ", "N" + good[1:], good[1:], good + "q", "nibi1", "1", "nibi1é",
			"nibi1ppppppppppppppppppppppppppppppppqf0g35l", "nibi1ppppppppppppppppppppppppppppppppppppppppppppppppppp3q4n70s",
			encode("nibi", nil), encode("nibi", make([]byte, 1)), encode("nibi", make([]byte, 2)), encode("nibivaloper", make([]byte, 32)),
			encode("ni1bi", make([]byte, 32)), encode("nibi", make([]byte, 408)), encode("nibi", make([]byte, 410)),
			encode("nibi", make([]byte, 1012)), encode("nibi", make([]byte, 1013)),
		} {
			add(text)
		}
		return out
	}
	r := rand.New(rand.NewSource(seed))
	for range n {
		size := pick(r, 32, 32, 32, 52, 52, r.Intn(60), r.Intn(60), 400+r.Intn(20))
		groups := make([]byte, size)
		for i := range groups {
			groups[i] = byte(r.Intn(32))
		}
		if size > 0 && r.Intn(2) == 0 {
			groups[size-1] &= pick(r, byte(0), 16, 24, 28, 30) // zero padding
		}
		text := encode(pick(r, "nibi", "nibi", "nibi", "nibi", "nibi", "nibi", "nibivaloper", "cosmos", "n", "nibi1"), groups)
		switch r.Intn(8) {
		case 0:
			text = strings.ToUpper(text)
		case 1:
			b := []byte(text)
			b[r.Intn(len(b))] = pick(r, byte('q'), 'p', '1', 'b', 'Q', ' ', '~', 0x7f, 0)
			text = string(b)
		case 2:
			i := r.Intn(len(text))
			text = text[:i] + text[min(len(text), i+1+r.Intn(2)):]
		}
		add(text)
	}
	return out
}
