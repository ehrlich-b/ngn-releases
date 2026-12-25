# Training data for the NGN 0.6.0 network

The embedded network has SHA-256
`a3b04ca8cf9e2724a8f0fbaa202093c0154eb5fa9f10ee4a41faec4743ac3f68`. It was
trained from scratch (no earlier network or checkpoint as a starting point) with
NGN's own trainer. The complete description of how the data was altered and how
the network was trained is in [TRAINING-METHOD.md](TRAINING-METHOD.md).

## Sources

The training input held 9,004,689,374 records: 4,504,689,374 from four files of
`official-stockfish/master-binpacks` and 4,500,000,000 from six files of
`linrock/test80-2024`.

### official-stockfish/master-binpacks

Address: <https://huggingface.co/datasets/official-stockfish/master-binpacks/tree/1e095a758c630bc58d0b6dac4da44fcd38ac89c2>
(revision `1e095a758c630bc58d0b6dac4da44fcd38ac89c2`). The page is tagged `odbl`,
the Open Database License (ODbL).

| File | Bytes | SHA-256 | Records used |
| --- | ---: | --- | ---: |
| `farseerT76.binpack` | 6,141,321,549 | `255956f2d28d78e5eb050aa542d768b0d8e0667ea09bb250effc83706f26da54` | 1,738,363,377 |
| `T60T70wIsRightFarseer.binpack` | 32,981,564,118 | `8c329b988c02bdf4ccc13b3cc627f69531b8b6bb1719f17f775f49476d045c70` | 1,190,727,120 |
| `nodes5000pv2_UHO.binpack` | 40,292,454,358 | `7a80e6d233d4df954e162e0d992b768bf1799154289f08299735ddd1ba2bdc34` | 875,006,709 |
| `test80-2022-08-aug-16tb7p.v6-dd.min.binpack` | 10,809,713,086 | `0d22957b8d4f0f8e6f2913be7b744b2dab5178c3563e0f916312d0d94c28b92b` | 700,592,168 |

The farseerT76, T60/T70 and T80 files are Leela Chess Zero training data as
repackaged for Stockfish. `nodes5000pv2_UHO.binpack` holds positions generated
with Stockfish.

### linrock/test80-2024

Address: <https://huggingface.co/datasets/linrock/test80-2024/tree/d444ef180d51afc807bfc9436ad3c86a7a04e693>
(revision `d444ef180d51afc807bfc9436ad3c86a7a04e693`). Each file name below is
followed by `.min-v2.v6.binpack.zst`.

| File | Bytes | SHA-256 | Records used |
| --- | ---: | --- | ---: |
| `test80-2024-01-jan-2tb7p` | 7,687,798,524 | `dd233aea41b23bc5fbecade91e78080d785472742f02d04e83d66192d634d9c7` | 750,000,000 |
| `test80-2024-02-feb-2tb7p` | 6,908,056,676 | `3343adf28e40d531166308d9ba4b26bdaccfbc52b6259fdea4496c441e409e40` | 750,000,000 |
| `test80-2024-03-mar-2tb7p` | 8,760,594,062 | `c4ee5a778d4dc4129f1f851355e9235e7b8d5ccec57c30719bdd48d58b400535` | 750,000,000 |
| `test80-2024-04-apr-2tb7p` | 12,305,706,625 | `2127410e81993dc4cd77592b4e0eab731b6298008d7ca44cb7a1659f72dc1f56` | 750,000,000 |
| `test80-2024-05-may-2tb7p` | 8,846,416,555 | `8ee8038e734a2ad33a28b7035a8fc15d42becb0eeb36771eec7cf11508f9ad17` | 750,000,000 |
| `test80-2024-06-jun-2tb7p` | 7,900,797,810 | `0622b18c23c11250d66d149db24795b05f4baec0bca1ab319f85a6589bd69658` | 750,000,000 |

## Terms

The page of `linrock/test80-2024` states no license: it has no license tag and no
README (read 2026-12-23). The files derive from Leela Chess Zero's T80 training
data. That collection carries this notice at
<https://storage.lczero.org/files/training_data/LICENSE.txt>:

> This collection of training data for Leela Chess Zero is made available under
> the Open Database License: http://opendatacommons.org/licenses/odbl/1.0/. Any
> rights in individual contents of the database are licensed under the Database
> Contents License: http://opendatacommons.org/licenses/dbcl/1.0/

NGN treats the 2024 files as ODbL because their source is.

Contains information from `official-stockfish/master-binpacks` and from Leela
Chess Zero training data, made available under the
[Open Database License 1.0](https://opendatacommons.org/licenses/odbl/1-0/)
([local copy](../LICENSES/ODbL-1.0.txt)). The data files hold search scores from
Stockfish and Leela Chess Zero.

## What the ODbL asks for at release

The network is a work produced from a database that NGN altered. Section 4.3
asks for a notice naming the source database and its license: the paragraph
above. Section 4.6 asks for the altered database, or a file containing all the
alterations or the method of making them. NGN gives the method:
[TRAINING-METHOD.md](TRAINING-METHOD.md). The release's training-method archive
adds the two inputs the method needs that are not downloadable from the sources
above, `conflicts.bin` and `score-map.json`. The data itself is not
redistributed. The altered database keeps the ODbL terms. NGN's GPL-3.0-only
grant covers the engine and the network and does not replace them.

## Older networks in the source tree

`engine/nets/` also holds four earlier networks, and a build without the
`ngn_candidate` tag embeds one of them (`ngn-h768-b8ba4c8d.nnue`). The 0.3.0
network (`c6c12796`) is described in
[LICENSES/TRAINING-DATA.txt](../LICENSES/TRAINING-DATA.txt). This document does
not restate the training data of the other three.
