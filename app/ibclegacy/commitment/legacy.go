package commitment

import "strings"

func (mp MerklePath) String() string { return "/" + strings.Join(mp.KeyPath, "/") }
