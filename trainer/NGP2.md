# Training and evaluating NGP2

Use `python -m trainer.train --head-kind stack-dual-skip --psqt-buckets 8 --kb-map kb16 --king-factorizer --ft-weight-decay 0 --sparse-features --data-format archive --data TRAIN.bf --out RUN`.
Select `affine-i16` for the affine ablation, or `--psqt-buckets 0` to disable
PSQT. The paired NGP2 heads accept 1–32 king buckets and widths that are
multiples of 64 from 64 to 2048. Training uses the float forward by default.
`--fake-quantize` uses export-exact scores with straight-through gradients.
The KB16 map mirrors files about the center and allocates four king buckets
per home rank, then groups files farther up the board.

To split KB16 into four mirrored file buckets on every relative rank, use
the original KB16 checkpoint as `SRC.pt`. From the repository root, create
a fresh directory for the warm start and the two engine exports.

```sh
mkdir ../kb32 &&
python -m trainer.expand_kings SRC.pt kb32 ../kb32/OUT.pt &&
python -m trainer.export SRC.pt ../kb32/W.nnue &&
python -m trainer.export ../kb32/OUT.pt ../kb32/KB32.nnue &&
(cd ../kb32 && sha256sum OUT.pt W.nnue KB32.nnue > SHA256SUMS)
```

Keep the checkpoint with the exports. The engine files contain quantized
weights with shared rows folded in, so they cannot recover the training
weights. After copying the directory, run `sha256sum -c SHA256SUMS` inside it.

The tool copies each parent’s transformer and PSQT rows into its children.
Shared rows, pawn pairs and heads stay unchanged. Start a fresh optimizer
with `--kb-map kb32 --init-from ../kb32/OUT.pt` and the original architecture flags.
The output omits optimizer state and cannot be used with `--resume`.

`--pp3wide` trains a separate, zero-initialized transformer table of 1,488
pawn-pair rows. Each perspective adds its active rows before clipping and
pairing. The feature uses the own king's mirror and Black's rank flip.
The flag defaults to off and emits a version 2 export in that mode.

`--loss-power P` selects the mean absolute probability error raised per
position to a finite power greater than 1. The default is squared error.
At exactly `--loss-power 3`, training multiplies the cubic term by 10 to
reduce the effect of AdamW epsilon on sparse gradients. This scale is
included in training loss and leaves the auxiliary sigma term unchanged.
Validation always uses squared error. Resume requires the same power.
Older checkpoints without a power use 2.

Use `--init-from RUN/latest.pt` with the same model architecture to start a
weight-only fine-tune at epoch and step zero. The optimizer and schedule are
new, so options such as `--fake-quantize --lr 5e-5 --epochs 1` can change.
`--resume` continues the original run and checks its settings.

For `stack-dual-skip`, `--skip-init FLOAT` sets the initial skip coefficient
(default `1.0`). `--skip-no-wd` disables its weight decay (off by default).
`--sigma-head` (off by default) learns the absolute error of the eval in
centipawns. `--sigma-loss-weight` defaults to `0.05`. The head reads the
clipped L2 activations in `[0, 1]` and scales its softplus output to cp
using the eval head's scale.
`--sigma-detach-l2` defaults to on. Use `--no-sigma-detach-l2` to let the
auxiliary loss also train L2 and its inputs. The eval used to compute the
error target is always detached. A checkpoint without sigma can initialize
the shared weights of a model with sigma through `--init-from`.

Sigma training requires a held-out split, for example `--validation-data`
with NGNP shards. Each epoch reports `val_sigma_mae` in cp and
`val_sigma_corr` (Pearson correlation, reported as zero for a constant
input). Each sigma checkpoint saves a `.sigma.json` sidecar with the 32
weights in L2 order, the bias, and the `scale_cp` multiplier to apply
after softplus. The `.nnue` contains the eval weights.

Checkpoints export via `python -m trainer.export CHECKPOINT.pt OUTPUT.nnue`.
Evaluate the result with `python -m trainer.ngp2_refeval OUTPUT.nnue 'FEN'`,
or supply one FEN per line on stdin. Scores are in centipawns from the
side-to-move perspective. The reference accepts canonical NGNP records
through `NGP2Network.evaluate_record`, including records decoded by `Archive`.

The little-endian 96-byte header is `<4s7I64s`: `NGP2`, version 2,
width, king count, head kind (1 affine or 2 stack), PSQT buckets (0 or 8),
flags (0 affine or 7 stack), reserved zero, and the 64-byte king map. The
payload starts with int16 transformer biases and feature rows, followed
by optional int32 PSQT rows with eight values per feature. Shared
transformer and PSQT weights are folded into their bucket rows before
quantization. Eight material-bucket heads follow in piece-count order.
Version 3 inserts the PP_3Wide int16 table at scale 254 between the piece
transformer and PSQT. See `ngp2_wire.py` for row order. The Python integer
evaluator reads versions 2, 3 and 4.

### T50416 (v4, opt in)

Use `--t50416 --sparse-features --pp3wide --kb-map kb16 --head-kind stack-dual-skip --psqt-buckets 8`
with eight material buckets. Set `--ft-weight-decay` explicitly. The T matrix
starts at zero, shares FT decay and has no bias, PSQT or factorizer of its
own. NGNN5 threat rows are a separate layout. V4 requires the exact KB16
map, header fields 4,H,16,2,8,7,0 and the v3 PP section. Immediately after
PP it stores 50,416 rows of H signed bytes at scale 254 in [-126,126].
Row order is defined by `trainer.t50416.t50416_keys`. Its SHA-256 is
`b3761c409f9409bc745184cd1f57dd9b44f90a603bd3453267fa7a150b82253f`.
Both readers recompute compact eligibility over the joint PS and T extrema
and PP groups. A negative minimum margin requires wide accumulation.

Use `--resume RUN/latest.json` with `--keep-best-only`, or `--resume RUN/epoch-0001.json`
for per-epoch saves. These manifests also work as inputs to `trainer.export`.
Each binds a generation containing `state.pt`, `net.nnue` and diagnostic
`net.nnue.json` by SHA-256. Keep all three files together. Input hashing
for a full continuation reads the complete input files. Changes to the split,
optimizer order or cosine horizon invalidate continuation. `--trace-steps N`
and `--audit-batches` write timings and ordered batch digests to `timing.jsonl`.

Enable `PP3WideThreats` before loading the native v4 EvalFile, with no side
table installed. The network owns its table. Unload it or switch to a legacy
network before turning off the option. The descriptor is diagnostic only.
`python -m trainer.ngp2_refeval --trace FILE.nnue 'FEN'` emits raw integer
stages and the 110/85 production score.

Each affine head stores one int32 bias and H int16 weights (weight Q6).
Each stack head stores L1's 16 int32 biases and `[H/4,16,4]` int8
weights, then L2's 32 int32 biases and `[8,32,4]` int8 weights, then
L3's int32 bias and int32 Q6 skip weight followed by 32 int8 weights.
The layout is contiguous. An IEEE CRC32 covers the header and payload.

Transformer sums use wide accumulators, clip to [0,254], then pair the
halves with product shifted right by 9. Stack L1 lanes 0–14 feed squared
and linear clipped activations with shifts 19 and 6, each padded with
one zero; raw lane 15 feeds the skip via a signed product shifted right
by 12. The optional STM-relative PSQT difference is divided by 2 with
truncation toward zero. Add it to the head score, divide by 64 with the
same signed truncation, and clamp to ±24999 cp. The exporter and reader
check signed bounds for the head and PSQT arithmetic.
