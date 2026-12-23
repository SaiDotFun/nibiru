package db

// copyBatchBytes bounds the keys and values buffered in one batch by Copy.
const copyBatchBytes = 16 << 20

// Copy writes every key and value of src into dst in key order, in batches,
// and syncs the last batch. It is meant for converting an old GoLevelDB
// database to Pebble. Keys already in dst that src lacks are left alone.
func Copy(dst, src DB) error {
	itr, err := src.Iterator(nil, nil)
	if err != nil {
		return err
	}
	defer itr.Close()

	batch := dst.NewBatch()
	defer func() { _ = batch.Close() }()
	size := 0
	for ; itr.Valid(); itr.Next() {
		key, value := itr.Key(), itr.Value()
		if err := batch.Set(key, value); err != nil {
			return err
		}
		size += len(key) + len(value)
		if size < copyBatchBytes {
			continue
		}
		if err := batch.Write(); err != nil {
			return err
		}
		if err := batch.Close(); err != nil {
			return err
		}
		batch = dst.NewBatch()
		size = 0
	}
	if err := itr.Error(); err != nil {
		return err
	}
	return batch.WriteSync()
}
