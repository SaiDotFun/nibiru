// Package eventattrs implements ordered construction of event attributes.
package eventattrs

import abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"

// Ordered builds an attribute list with at most one value per key. The first
// occurrence determines the position and the last occurrence determines the value.
type Ordered struct {
	attrs     []abci.EventAttribute
	positions map[string]int
}

// New reserves space for the expected number of attributes.
func New(capacity int) *Ordered {
	return &Ordered{
		attrs:     make([]abci.EventAttribute, 0, capacity),
		positions: make(map[string]int, capacity),
	}
}

// Set adds an attribute or replaces an existing attribute in place.
func (o *Ordered) Set(attr abci.EventAttribute) {
	if pos, exists := o.positions[attr.Key]; exists {
		o.attrs[pos] = attr
		return
	}
	if o.positions == nil {
		o.positions = make(map[string]int)
	}
	o.positions[attr.Key] = len(o.attrs)
	o.attrs = append(o.attrs, attr)
}

// Take transfers the ordered slice to the wire type and clears the builder.
func (o *Ordered) Take() []abci.EventAttribute {
	attrs := o.attrs
	*o = Ordered{}
	return attrs
}
