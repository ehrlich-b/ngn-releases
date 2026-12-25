# NGN 0.6.0 data and network method

The 0.6.0 network has SHA-256
`a3b04ca8cf9e2724a8f0fbaa202093c0154eb5fa9f10ee4a41faec4743ac3f68`. It was
randomly initialized (seed 20266208) and trained by NGN's `trainer/`. No trained
network, checkpoint or optimizer state was an input. Sources, sizes, hashes and
licenses are in [TRAINING-DATA.md](TRAINING-DATA.md). This document describes
every alteration made to the source data.

Two routes fed the trainer:

1. Four files were converted once into record archives (`.bf`).
2. Six 2024 files were converted while training ran, by `cmd/binpack-stream`.

Both routes decode Stockfish's `.binpack` format, keep quiet positions, map the
raw search score onto one scale and write 32-byte records.

## Record format

Each record is 32 bytes, seen from the side to move. When Black is to move the
board is flipped vertically and the colors are swapped.

| Bytes | Content |
| --- | --- |
| 0-7 | occupancy bitboard, little-endian, a1 is bit 0 |
| 8-23 | one 4-bit code per occupied square in square order, low half first: bit 3 set for the opponent's pieces; bits 0-2 pawn 0, knight 1, bishop 2, rook 3, queen 4, king 5 |
| 24-25 | score, signed 16-bit, little-endian |
| 26 | game result for the side to move: 0 loss, 1 draw, 2 win |
| 27 | own king square |
| 28 | opponent king square, exclusive-or 56 |
| 29-31 | zero |

## Score map

`score-map.json` holds 64 (raw score, NGN score) knots. A raw score is first
multiplied by the file's raw scale, then interpolated linearly between knots,
held at the outer knots beyond them, and rounded to the nearest integer (halves
away from zero). Records with a mapped score beyond 10,000 in size are dropped.
The NGN score is read as a win probability by `1 / (1 + exp(-score / 400))`.

The knots were fitted once, on positions from the August 2022 T80 file labeled
by Stockfish 18. 104,278 labeled calibration positions were matched; after
dropping 10,704 without a score, 93,574 remained. They were split into 64 groups
of equal size by raw score. Each knot is a group's median raw score and median
Stockfish 18 score, with the medians forced to be non-decreasing.

The copy in `cmd/binpack-stream/score-map.json` has the same knot values.

## Raw scales

Each file's raw scores were scaled to match the August 2022 T80 file. For one
file, take the eligible training records (see the filters below) with a score
under 32,000 in size. Clamp each score to -2,000..2,000 and count results in bins
25 wide. Over the bins with centers within 1,000 of zero, fit
`E(raw) = 1 / (1 + exp(-raw / k))` to the mean result by weighted least squares,
with a ternary search for k in 20..5,000. The raw scale is k of the reference
file divided by k of this file.

| File | k | Raw scale |
| --- | ---: | ---: |
| T80, August 2022 (reference) | 280.3838524979452 | 1.0 |
| farseerT76 | 277.48256081036016 | 1.010455762261643 |
| T60/T70 | 280.435515294468 | 0.9998157765557313 |
| nodes5000pv2_UHO | 279.2424605051565 | 1.0040874585860757 |

The six 2024 files use the farseerT76 scale, 1.010455762261643, because they
share its score encoding. No separate fit was made for them.

## The four archives

They were made by an earlier NGN conversion tool (Rust, `sfbinpack` 0.6.4). That
tool is not part of this release, so its rules are given here in full.

A chain is one stored starting position in a `.binpack` file together with the
continuation moves that follow it. Chains are numbered from 0 in file order.

A position was eligible when all of these held:

- its game ply was at least 8;
- it had at most 32 pieces and exactly one king of each color;
- the side to move was not in check;
- the stored best move was a legal quiet move: an ordinary move (no castling,
  promotion or en passant) to an empty square that does not leave the mover's
  king in check;
- its chain fell in the training split: take SHA-256 of the bytes
  `ngn-k4-chain-split-v1`, one zero byte, the number 26092001 (64-bit
  little-endian), the source file's SHA-256 (32 bytes) and the chain number
  (64-bit little-endian). Read the first 8 digest bytes as a little-endian
  number. The chain is used when that number modulo 100 is 0 to 96.

### Conflicting positions

An eligible position was then excluded when its input key was listed in
`conflicts.bin` (210,844,800 bytes, SHA-256
`bff4bd784b3431559c843ce7762700e49ad02fd1930f772d7f42c015fccdf857`). The file
has 5,271,120 records of 40 bytes, and the first 32 bytes of each are a key. It
was made from the T80 file by an earlier NGN tool and applied to all four files.

The key is SHA-256 of: the bytes `ngn-k4-input-v1` and one zero byte; then, for
the side to move and then the other side, the number of pieces (16-bit
little-endian) and that side's feature numbers in ascending order (16-bit
little-endian each); then one byte, `min((pieces - 2) / 4, 7)`, rounded down.

A feature number is `bucket * 768 + c * 384 + type * 64 + square`. `c` is 0 for
the perspective's own pieces and 1 for the other side's. `type` is as in the
record format. For Black's perspective the squares are flipped vertically
(exclusive-or 56). If the perspective's king is on files e to h, squares are also
mirrored (exclusive-or 7). `bucket` depends on the perspective's king square
after the vertical flip only: first rank `1 1 0 0 0 0 1 1` (files a to h),
second rank 2, ranks 3 to 8 bucket 3. This input layout is that of Rodent V1.2
(Naman Thanki and Pawel Koziol).

### Sampling, shuffling and conversion

Sampling was deterministic. A position was kept when the first two bytes of its
input key, read as a little-endian number, modulo 1,000 were below the file's
keep value.

| File | Keep, per thousand | Positions decoded | Eligible training positions | Excluded as conflicting | Kept |
| --- | ---: | ---: | ---: | ---: | ---: |
| farseerT76 | 1,000 | 2,670,753,043 | not recorded | not recorded | 1,738,363,377 |
| T60/T70 | 129 | 13,765,297,342 | 9,287,986,694 | 125,547,436 | 1,190,727,120 |
| nodes5000pv2_UHO | 88 | 13,937,427,120 | 9,931,567,501 | 59,003,009 | 875,006,709 |
| T80, August 2022 | 293 | 3,801,599,910 | 2,798,791,538 | 33,306,392 | 816,035,211 |

Kept positions were written, in decode order, to 256 bucket files. The bucket of
each was the next value of a splitmix64 generator modulo 256. The buckets were
then processed in order. In each, records with a raw score of 32,000 or more in
size (Stockfish's "no value" marker is 32002) were dropped, the score was scaled
and mapped, records beyond 10,000 were dropped, and the bucket was shuffled
(Fisher-Yates, from the last element down, with a second splitmix64 generator
that continues across buckets). The buckets were concatenated.

| File | Bucket seed | Shuffle seed | Dropped, no value | Dropped, beyond 10,000 | Final records | Archive bytes | Archive SHA-256 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| farseerT76 | 2026100901 | 2026100911 | 0 | 0 | 1,738,363,377 | 55,627,628,064 | `a9ad07afcfeefca0d3080a2ac06657e334bf47645448ca183b51202f4412f8b3` |
| T60/T70 | 2026120201 | 2026120211 | 0 | 0 | 1,190,727,120 | 38,103,267,840 | `7789710c2f4439def59e6ce8df1634aed1eee421b9bab108311890d99a50aa4f` |
| nodes5000pv2_UHO | 2026120204 | 2026120214 | 0 | 0 | 875,006,709 | 28,000,214,688 | `e0f28b4e6ce77e955f12503d4027689b633c13dd330b000a54c2503c92a34263` |
| T80, August 2022 | 2026120202 | 2026120212 | 115,443,043 | 0 | 700,592,168 | 22,418,949,376 | `0dac668202729bdc6e358940a9655215b2ed2488c953f8c87365710542f57d1b` |

## The six 2024 files

`cmd/binpack-stream` read each `.zst` file in file order with one decoder. It
stops with an error on a raw score outside -26,624..26,624 other than 32002. It
skipped a position when any of these held:

- the raw score was 32002 (no value);
- the game ply was under 8;
- the side to move was in check;
- the stored best move was a capture, castling or a promotion, or was not a
  pseudo-legal quiet move (its own piece, a geometrically possible move, an empty
  destination);
- the mapped score was beyond 10,000 in size.

Unlike the four archives, these files had no training-split chain filter, no
conflict exclusion, no sampling and no test that the best move leaves the king
safe. Each used raw scale 1.010455762261643. Only the first 750,000,000 eligible
positions of each file were used.

A full-file check of each file with the same build of the tool recorded:

| Month, 2024 | Positions decoded | Skipped, no value | Largest raw score size |
| --- | ---: | ---: | ---: |
| January | 3,511,635,808 | 645,658,827 | 26,624 |
| February | 3,159,293,215 | 582,802,651 | 26,624 |
| March | 4,002,807,615 | 738,498,588 | 26,624 |
| April | 5,617,793,487 | 1,036,539,241 | 26,624 |
| May | 4,034,359,673 | 745,553,646 | 26,624 |
| June | 3,606,037,815 | 666,614,259 | 26,624 |

## Splits and mixing

A record is held out of training when the low 10 bits of a 64-bit hash of its
board (occupancy and piece codes only, not score or result) are zero, so about 1
record in 1,024. The hash is `board_hash` in `trainer/archive.py`, seed 20261006.
This applies to the archives and to the 2024 files. The validation set is a
fixed sample of 16,384 held-out records.

Each source contributes in proportion to its record count: the four archive
counts and 750,000,000 for each 2024 file, 9,004,689,374 in all. An epoch is
735,000,000 positions drawn in these proportions from one continuing stream, so
an epoch is a sample and not a full pass. Archives are read as 262,144-record
blocks in random order, shuffled within each block. Each 2024 stream passes
through a 65,536-record shuffle buffer and restarts from the start of its prefix
when it ends. Every batch is shuffled again (seed 20266208). Source number i,
counted from 0 in the order nodes5000pv2_UHO, T60/T70, T80, farseerT76, then
January to June 2024, has its stream seeded with 20266208 + i. The trainer
orders the archives by their full path, so a rerun must keep that order.

## Network

- Inputs, for each of two perspectives: 768 piece-square inputs in 16 king
  buckets with horizontal mirroring (map `kb16`, `trainer/kb_maps/kb16.json`),
  with a shared "factorizer" table added to every bucket during training; 1,488
  pawn-pair inputs (`PP3Wide`); and 50,416 inputs for pieces attacking pieces
  (`T50416`, row list SHA-256
  `b3761c409f9409bc745184cd1f57dd9b44f90a603bd3453267fa7a150b82253f`).
- Hidden layer: 768 units per perspective, pairwise activation.
- Output head: layers of 16, 32 and 1 units with a skip connection, 8 copies
  chosen by piece count, plus an 8-bucket piece-square output (PSQT) initialized
  from piece values 100, 310, 330, 500 and 950.

## Training

One run, 120 epochs of 735,000,000 positions (88,200,000,000 presentations),
5,383,320 steps of 16,384. It took 63.5 hours on one CUDA GPU with PyTorch
2.7.0 (CUDA 12.8) in bf16 precision.

- Optimizer: AdamW, weight decay 0.01 (none on biases).
- Learning rate: cosine from 0.0002 to 0.0000005 over all steps.
- Loss: squared error between `sigmoid(eval / 400)` and the target
  `0.9 * sigmoid(score / 400) + 0.1 * result`, with result 0, 0.5 or 1.
- Weights are clipped to their quantized range after every step.

The shipped file is the network exported after epoch 120.

The command, with local directories removed (`ARCH` holds the four archives,
`DATA` the six downloads):

```sh
python -m trainer.train \
  --data ARCH/t76.bf ARCH/t6070.bf ARCH/t80.bf ARCH/n5k.bf --data-format archive \
  --binpack-command ./binpack-stream --binpack-manifest test80-2024.jsonl \
  --binpack-new DATA/FILE --binpack-prefix DATA/FILE=750000000 \
  --binpack-scale DATA/FILE=1.010455762261643 \
  --archive-split-seed 20261006 --archive-holdout-modulus 1024 \
  --binpack-keep 1 --binpack-shuffle-records 65536 --block-records 262144 \
  --binpack-validation-records 16384 --binpack-workers 1 --feeder-workers 0 \
  --drop-flags 15 --min-ply 0 --t50416 --pp3wide --hidden 768 \
  --head-kind stack-dual-skip --kb-map kb16 --king-factorizer --sparse-features \
  --buckets 8 --psqt-buckets 8 --batch 16384 --lr 0.0002 --decay cosine \
  --min-lr-ratio 0.0025 --weight-decay 0.01 --ft-weight-decay 0.01 \
  --wdl 0.9 --k 400 --seed 20266208 --device cuda --precision bf16 --threads 2 \
  --telemetry-every 1000 --keep-best-only \
  --positions-per-epoch 735000000 --epochs 120 --out OUT
```

The three `--binpack-new`, `--binpack-prefix` and `--binpack-scale` arguments are
repeated for each of the six 2024 files, January to June.

`--binpack-manifest` takes one line per file from `binpack-stream validate`
(file SHA-256, positions decoded and skipped, largest raw score). `--drop-flags`
and `--min-ply` have no effect on these inputs.

The run added a small measurement patch to the trainer that records timings. It
does not change the arithmetic. A rerun is not expected to give the same bytes,
because GPU training is not bit-exact.

To make `binpack-stream`, run `go build ./cmd/binpack-stream` in this release's
source. It calls `zstd` to decompress.
