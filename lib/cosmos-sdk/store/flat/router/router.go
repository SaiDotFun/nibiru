// Package router sends a whole request to one of two stores by height: the flat
// store, or the IAVL store frozen at the last height before activation.
package router

import (
	"errors"
	"fmt"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// ErrGap means neither store covers a height that lies between them.
var ErrGap = errors.New("router: height is between the frozen and flat stores")

// Coverage is an inclusive range of heights that a source has verified.
type Coverage struct{ First, Last int64 }

func (c Coverage) has(height int64) bool { return c.First <= height && height <= c.Last }

// Source opens views at one height. Coverage is read once per request, so it
// may grow or shrink while requests run. At must return an error when the
// height was pruned after Coverage was read.
type Source[V any] struct {
	Coverage func() (Coverage, error)
	At       func(height int64) (V, error)
}

// Router picks the store for a request. V is what a request reads through: a
// types.CacheMultiStore for the app, or a flat.Reader.
type Router[V any] struct {
	Flat   Source[V]
	Frozen Source[V]
}

// At returns one view for the whole request. It never falls back to the other
// store after an error, and callers must not look up single keys elsewhere: a
// key that is missing from the view did not exist at that height.
func (r Router[V]) At(height int64) (V, error) {
	var none V
	flatCov, err := r.Flat.Coverage()
	if err != nil {
		return none, err
	}
	if height > flatCov.Last {
		return none, fmt.Errorf("%w: %d, tip is %d", flat.ErrFutureHeight, height, flatCov.Last)
	}
	if flatCov.has(height) {
		return r.Flat.At(height)
	}
	frozen, err := r.Frozen.Coverage()
	if err != nil {
		return none, err
	}
	switch {
	case frozen.has(height):
		return r.Frozen.At(height)
	case height > frozen.Last:
		return none, fmt.Errorf("%w: %d, frozen ends at %d, flat starts at %d",
			ErrGap, height, frozen.Last, flatCov.First)
	}
	return none, fmt.Errorf("%w: %d", flat.ErrPruned, height)
}
