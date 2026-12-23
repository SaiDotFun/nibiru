package ics23

// Decompress will return a BatchProof if the input is CompressedBatchProof
// Otherwise it will return the input.
// This is safe to call multiple times (idempotent)
func Decompress(proof *CommitmentProof) *CommitmentProof {
	comp := proof.GetCompressed()
	if comp != nil {
		return &CommitmentProof{
			Proof: &CommitmentProof_Batch{
				Batch: decompress(comp),
			},
		}
	}
	return proof
}

func decompress(comp *CompressedBatchProof) *BatchProof {
	lookup := comp.LookupInners

	var entries []*BatchEntry

	for _, centry := range comp.Entries {
		entry := decompressEntry(centry, lookup)
		entries = append(entries, entry)
	}

	return &BatchProof{
		Entries: entries,
	}
}

func decompressEntry(entry *CompressedBatchEntry, lookup []*InnerOp) *BatchEntry {
	if exist := entry.GetExist(); exist != nil {
		return &BatchEntry{
			Proof: &BatchEntry_Exist{
				Exist: decompressExist(exist, lookup),
			},
		}
	}

	non := entry.GetNonexist()
	return &BatchEntry{
		Proof: &BatchEntry_Nonexist{
			Nonexist: &NonExistenceProof{
				Key:   non.Key,
				Left:  decompressExist(non.Left, lookup),
				Right: decompressExist(non.Right, lookup),
			},
		},
	}
}

func decompressExist(exist *CompressedExistenceProof, lookup []*InnerOp) *ExistenceProof {
	if exist == nil {
		return nil
	}
	res := &ExistenceProof{
		Key:   exist.Key,
		Value: exist.Value,
		Leaf:  exist.Leaf,
		Path:  make([]*InnerOp, len(exist.Path)),
	}
	for i, step := range exist.Path {
		res.Path[i] = lookup[step]
	}
	return res
}
