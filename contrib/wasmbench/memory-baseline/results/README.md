# Results

December 23, 2026, on googlebox: AMD EPYC 7B13, 16 cores, GOMAXPROCS=2, shared
with other builds. Median (range) of 10 samples per row, or 8 with the larger
state. Raw samples are in the `.jsonl` files. The flat store is `ud/rome-f4` at
`8a3a0bbb4`.

## Reading

- **An ordinary block of 100 bank sends** takes about 62 ms on IAVL with
  Pebble. With a free store, 45 ms remain. In a small profile of that remainder,
  checking the signatures is the largest part, a little under half.
- **Contract code is the floor of a sweep.** It takes 121, 172 and 409 ms on the
  Rust host in w1, w2 and w3. No store and no host removes it.
- **A free store helps the first sweep most.** From IAVL with Pebble to memory,
  block and commit medians go from 220 to 159 ms in w1, 325 to 258 in w2, and
  721 to 650 in w3. The saving is 60 to 70 ms each time, whatever the sweep
  costs.
- **Go's share grows with the number of VM calls.** Replacing Go saves at most
  33 ms in w1 (9 calls), 76 in w2 (263) and 220 in w3 (1,031). In w3 that is more
  than the store. Of w3's 220 ms, dispatch is 57, JSON 38 and queries 17. About
  100 more sit inside the Contract part, probably the setup of each call.
- **The flat store gets part of the way.** Its commit uses 12 to 15 ms of CPU in
  the sweeps against 22 to 52 on IAVL. In wall time it takes 25 to 35 ms against
  42 to 59, because it still waits for the disk.
- **The tree costs more as the state grows, and the flat store does not.** With
  200,000 extra Sai records, the w1 commit without a disk goes from 18 to 46 ms
  of CPU on IAVL. The flat store's goes from 14 to 16 ms, with its disk. Tree and
  hashing together go from 44 to 74 ms. Blocks change by 6% at most, and bank
  sends by less, because they do not touch those records.

## Care With These Numbers

- In w1, the steps read 29 ms for the disk and 44 for tree and hashing. But
  iavl-memory reads through MemDB, whose iterators are slow: 11.9 ms against 3.1
  on Pebble. So about 9 ms belong to the disk, which makes it about 37 and 35.
- The disk was busy with other work. Single commits took up to 1.9 s, so the wall
  time of the disk step is unreliable. Use the medians and the CPU columns.
- w2 was run twice, because the first run overlapped a disk stall. This is the
  second. Block medians of the two runs differ by at most 4%.
- w2 and w3 ran at the same time as each other.
- During w1 with the larger state, tasks waited on the disk about 30% of the time.
  Its wall times for Commit on Pebble, 159 and 114 ms, are too high.
- Mainnet had at least 130,438 Sai records in December. The extra records here
  copy the shapes of real keys, but they are synthetic.

## Small State

### sends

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

### w1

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

### w2

2103 records, 10 samples, load 24 to 25, milliseconds.

| Store | Block | Block CPU | Commit | Commit CPU |
| --- | ---: | ---: | ---: | ---: |
| iavl-pebble | 279.3 (262.7 to 371.1) | 306.8 (287.8 to 327.5) | 45.3 (34.4 to 1302.0) | 21.9 (20.8 to 52.5) |
| iavl-memory | 272.3 (260.9 to 307.6) | 293.8 (271.6 to 323.5) | 13.3 (12.6 to 31.4) | 13.9 (12.9 to 42.5) |
| flat-pebble | 268.4 (259.3 to 305.5) | 292.7 (269.9 to 327.2) | 25.4 (21.3 to 1866.0) | 11.6 (10.4 to 16.7) |
| memory | 257.3 (249.3 to 267.0) | 283.0 (254.1 to 291.6) | 1.0 (0.9 to 1.0) | 1.0 (0.9 to 1.1) |
| rust-memory | 184.3 (176.1 to 344.1) | 182.7 (181.0 to 190.9) | none | none |

| Step removes | Wall | CPU |
| --- | ---: | ---: |
| Disk | 76.3 (13.5 to 1298.7) | 14.8 (0.2 to 40.2) |
| Tree and hashing | 33.1 (20.8 to 53.3) | 27.8 (11.3 to 59.2) |
| Go around the Wasm calls | 75.6 (-93.2 to 90.3) | 100.7 (74.2 to 106.3) |

| Store | Contract | JSON | Get | Write | Iterate | Query | API | Outside | Crossings |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| iavl-pebble | 201.9 | 27.9 | 19.6 | 1.0 | 1.7 | 4.3 | 0.0 | 21.6 | 6247 |
| iavl-memory | 202.0 | 25.8 | 12.5 | 1.0 | 5.9 | 4.3 | 0.0 | 22.7 | 6247 |
| flat-pebble | 200.0 | 27.9 | 13.8 | 1.0 | 1.1 | 4.3 | 0.0 | 22.4 | 6247 |
| memory | 193.1 | 27.1 | 5.8 | 1.0 | 0.4 | 4.3 | 0.0 | 21.5 | 6247 |
| rust-memory | 172.0 | 6.0 | 1.0 | 0.3 | 0.1 | 0.7 | 0.0 | 0.0 | 6250 |

### w3

2103 records, 10 samples, load 29 to 25, milliseconds.

| Store | Block | Block CPU | Commit | Commit CPU |
| --- | ---: | ---: | ---: | ---: |
| iavl-pebble | 661.7 (634.8 to 774.4) | 711.9 (669.0 to 752.2) | 59.1 (39.6 to 1290.8) | 38.6 (20.7 to 60.9) |
| iavl-memory | 669.3 (648.0 to 779.4) | 713.7 (681.3 to 746.0) | 14.6 (13.0 to 25.8) | 15.4 (13.2 to 48.1) |
| flat-pebble | 667.6 (625.2 to 734.4) | 712.2 (659.1 to 738.5) | 35.2 (21.9 to 1914.0) | 15.1 (11.0 to 45.0) |
| memory | 649.1 (620.4 to 980.2) | 707.0 (669.3 to 727.5) | 1.1 (1.1 to 1.5) | 1.1 (1.1 to 2.5) |
| rust-memory | 431.4 (427.2 to 484.0) | 450.4 (446.4 to 462.7) | none | none |

| Step removes | Wall | CPU |
| --- | ---: | ---: |
| Disk | 32.6 (0.5 to 1293.4) | 17.4 (-33.9 to 46.5) |
| Tree and hashing | 40.2 (-302.9 to 151.0) | 29.5 (2.6 to 81.7) |
| Go around the Wasm calls | 220.3 (191.5 to 497.5) | 258.7 (222.0 to 280.3) |

| Store | Contract | JSON | Get | Write | Iterate | Query | API | Outside | Crossings |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| iavl-pebble | 520.3 | 53.1 | 31.4 | 3.5 | 1.8 | 19.2 | 0.0 | 57.1 | 27995 |
| iavl-memory | 504.5 | 52.5 | 24.2 | 3.6 | 5.8 | 19.6 | 0.0 | 57.8 | 27995 |
| flat-pebble | 504.9 | 51.1 | 24.5 | 3.5 | 1.2 | 18.7 | 0.0 | 55.5 | 27995 |
| memory | 510.3 | 52.6 | 16.6 | 3.5 | 0.4 | 20.5 | 0.0 | 56.7 | 27995 |
| rust-memory | 408.8 | 14.7 | 6.9 | 1.8 | 0.1 | 3.4 | 0.0 | 0.0 | 27998 |

## 200,000 Extra Sai Records

### sends

202490 records, 8 samples, load 18 to 18, milliseconds.

| Store | Block | Block CPU | Commit | Commit CPU |
| --- | ---: | ---: | ---: | ---: |
| iavl-pebble | 51.1 (49.2 to 53.2) | 51.2 (49.5 to 53.3) | 31.1 (10.0 to 488.9) | 3.8 (3.1 to 5.8) |
| iavl-memory | 48.2 (47.3 to 83.6) | 48.7 (47.5 to 166.7) | 2.4 (1.9 to 2.6) | 2.5 (2.0 to 5.6) |
| flat-pebble | 47.8 (46.6 to 49.2) | 48.3 (46.7 to 49.4) | 5.3 (3.6 to 29.9) | 0.8 (0.7 to 1.6) |
| memory | 43.5 (42.5 to 61.7) | 43.6 (43.0 to 119.3) | 0.0 (0.0 to 0.1) | 0.0 (0.0 to 0.1) |

| Step removes | Wall | CPU |
| --- | ---: | ---: |
| Disk | 30.8 (9.4 to 489.2) | 3.5 (-115.1 to 5.3) |
| Tree and hashing | 6.4 (-10.7 to 42.4) | 6.6 (-67.9 to 128.1) |

### w1

201621 records, 8 samples, load 20 to 28, milliseconds.

| Store | Block | Block CPU | Commit | Commit CPU |
| --- | ---: | ---: | ---: | ---: |
| iavl-pebble | 187.6 (178.3 to 240.1) | 189.7 (180.6 to 199.5) | 159.4 (84.5 to 474.5) | 68.4 (60.5 to 75.7) |
| iavl-memory | 181.7 (175.9 to 211.5) | 183.5 (180.7 to 218.9) | 48.4 (41.4 to 82.9) | 45.8 (41.8 to 166.0) |
| flat-pebble | 169.3 (167.1 to 283.6) | 172.0 (169.5 to 511.2) | 113.8 (39.7 to 352.1) | 15.7 (13.0 to 41.3) |
| memory | 155.2 (150.5 to 161.0) | 158.1 (153.7 to 196.4) | 1.9 (1.6 to 4.7) | 2.0 (1.8 to 7.7) |

| Step removes | Wall | CPU |
| --- | ---: | ---: |
| Disk | 129.4 (33.7 to 440.0) | 25.5 (-134.8 to 42.2) |
| Tree and hashing | 74.1 (60.0 to 124.5) | 71.3 (22.6 to 228.4) |

| Store | Contract | JSON | Get | Write | Iterate | Query | API | Outside | Crossings |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| iavl-pebble | 137.0 | 15.3 | 24.9 | 0.9 | 4.2 | 0.2 | 0.0 | 7.0 | 5153 |
| iavl-memory | 131.3 | 14.8 | 12.6 | 0.9 | 11.3 | 0.2 | 0.0 | 6.7 | 5153 |
| flat-pebble | 142.8 | 15.0 | 14.2 | 1.0 | 2.6 | 0.2 | 0.0 | 7.4 | 5153 |
| memory | 126.6 | 15.3 | 5.6 | 0.8 | 1.2 | 0.2 | 0.0 | 7.3 | 5153 |
