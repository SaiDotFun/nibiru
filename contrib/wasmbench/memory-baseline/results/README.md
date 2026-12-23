# Results

December 23, 2026, on googlebox: AMD EPYC 7B13, 16 cores, GOMAXPROCS=2, shared
with other builds. Median (range) of 10 samples per row. Raw samples are in
`small-state.jsonl`. Not done yet: w2, w3, and a larger state.

## Reading

- **An ordinary block of 100 bank sends** takes about 62 ms on IAVL with
  Pebble. With a free store, 45 ms remain. In a profile of that remainder,
  checking the signatures is the largest part, a little under half.
- **A sweep that fills 128 orders** takes about 220 ms on IAVL with Pebble, 159
  with a free store, and at least 123 on a Rust host.
- **Compiled contract code is the floor of a sweep:** 127 of the 158 ms in
  memory and 120 of the 123 ms on the Rust host. No store or host removes it.
- **Disk, the tree, and Go each cost the sweep roughly 30 to 40 ms.** The table
  says 29, 44 and 33 ms. But iavl-memory reads through MemDB, whose iterators
  are slow: 11.9 ms against 3.1 on Pebble. So about 9 ms of the tree's 44 belong
  to the disk, which makes it about 37, 35 and 33.
- **The flat store gets part of the way.** It uses 13.8 ms of CPU to commit the
  sweep against 52.3 on IAVL, but still waits for the disk.

The ranges overlap for several rows, mostly in wall time, because the machine
was busy. The CPU columns are steadier.

## sends

2490 records, 10 samples, load 19 to 17, milliseconds.

| Store | Block | Block CPU | Commit | Commit CPU |
| --- | ---: | ---: | ---: | ---: |
| iavl-pebble | 50.1 (49.4 to 54.8) | 50.1 (49.6 to 53.0) | 12.0 (10.3 to 13.5) | 3.3 (2.5 to 3.6) |
| iavl-memory | 48.0 (45.4 to 55.8) | 48.2 (45.9 to 72.4) | 2.0 (1.6 to 2.5) | 2.2 (1.8 to 4.6) |
| flat-pebble | 47.7 (45.9 to 55.4) | 48.5 (46.1 to 49.7) | 5.3 (2.8 to 64.6) | 0.8 (0.8 to 1.1) |
| memory | 44.9 (41.7 to 54.1) | 45.0 (41.8 to 69.1) | 0.0 (0.0 to 0.1) | 0.0 (0.0 to 0.1) |

| Step removes | Wall | CPU |
| --- | ---: | ---: |
| Disk | 14.1 (3.7 to 17.3) | 3.8 (-23.7 to 8.9) |
| Tree and hashing | 5.8 (-3.8 to 9.4) | 6.3 (-18.1 to 25.1) |


## w1

1621 records, 10 samples, load 43 to 28, milliseconds.

| Store | Block | Block CPU | Commit | Commit CPU |
| --- | ---: | ---: | ---: | ---: |
| iavl-pebble | 177.9 (171.7 to 198.9) | 179.9 (175.2 to 219.8) | 41.6 (34.0 to 126.0) | 52.3 (23.4 to 57.7) |
| iavl-memory | 179.5 (170.1 to 283.7) | 183.2 (175.1 to 213.5) | 19.1 (15.5 to 27.9) | 18.1 (16.0 to 44.7) |
| flat-pebble | 170.3 (165.5 to 229.8) | 182.0 (169.8 to 204.8) | 31.4 (23.6 to 190.8) | 13.8 (13.0 to 15.3) |
| memory | 158.1 (152.0 to 173.7) | 159.2 (155.1 to 180.2) | 1.2 (1.1 to 1.2) | 1.2 (1.1 to 1.4) |
| rust-memory | 123.3 (122.0 to 155.3) | 126.4 (123.9 to 131.2) | none | none |

| Step removes | Wall | CPU |
| --- | ---: | ---: |
| Disk | 28.6 (-86.1 to 106.4) | 24.2 (1.5 to 42.2) |
| Tree and hashing | 44.4 (26.4 to 145.0) | 52.9 (27.7 to 71.9) |
| Go around the Wasm calls | 32.7 (19.6 to 47.5) | 33.6 (30.4 to 50.2) |

| Store | Contract | JSON | Get | Write | Iterate | Query | API | Outside | Crossings |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| iavl-pebble | 135.3 | 16.9 | 18.7 | 0.9 | 3.1 | 0.2 | 0.0 | 6.9 | 5153 |
| iavl-memory | 133.1 | 16.5 | 12.0 | 0.9 | 11.9 | 0.2 | 0.0 | 6.8 | 5153 |
| flat-pebble | 130.5 | 16.2 | 12.5 | 0.9 | 2.5 | 0.2 | 0.0 | 6.7 | 5153 |
| memory | 127.0 | 15.6 | 4.2 | 0.9 | 0.8 | 0.2 | 0.0 | 6.9 | 5153 |
| rust-memory | 120.5 | 3.9 | 0.7 | 0.4 | 0.1 | 0.1 | 0.0 | 0.0 | 5344 |

