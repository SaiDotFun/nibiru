package iavl

// Options define tree options.
type Options struct {
	// InitialVersion specifies the initial version number. If any versions already exist below
	// this, an error is returned when loading the tree. Only used for the initial SaveVersion()
	// call.
	InitialVersion uint64
}

// DefaultOptions returns the default options for IAVL.
func DefaultOptions() Options {
	return Options{}
}
