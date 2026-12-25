Changes from 0.5.0:

- **New network:** 768 hidden units per side, and it now sees which pieces attack which, and pairs of neighboring pawns. The design, inputs and layers both, is Stockfish's, credited in NOTICE. NGN's own trainer trained the network from scratch on positions scored by Stockfish and Leela Chess Zero.
- **Syzygy tablebases:** point `SyzygyPath` at your tablebase folder. No tablebase files are included.
- **Faster:** about 1.5 times as many positions a second as an earlier 0.6.0 build (about 1.4 times on processors without AVX-512).
- **Search:** more tuning of reductions, pruning and move ordering.
- **Fixes:** a won tablebase position can no longer be scored as a draw, impossible positions are refused, a FEN without move counters is accepted, and the hash table is set up at `isready` instead of on the clock.

**Strength:** This build scored 48.7% over 300 games against Crownd 1.0, Hobbes 4.0, Integral v8, pawnocchio 2.0.1 and Viridithas 20.0.0: 2 wins, 288 draws and 10 losses, or -9 Elo [-18, -2]. Those five are 8th to 13th on CCRL's 40/15 single-CPU list, at 3608 to 3611. The games were one thread at 40 moves in 450 seconds on a Ryzen 7 9800X3D, about CCRL's 40/15 pace, with 3-5-piece tablebases except against Hobbes. This is not a CCRL rating. An earlier 0.6.0 build beat 0.5.0 by +66.8 Elo [+54, +80] over 400 games at 60 seconds plus 0.5 seconds a move, one thread, no tablebases. This build is faster than that one and has not been measured against 0.5.0.

**Downloads:** Windows and Linux builds for x86-64 with AVX2. The network is embedded, so there is nothing else to install. Defaults are Threads 1, Hash 128 MB and Move Overhead 100 ms, with no pondering. Leave `PP3WideThreats` on, because the network needs it. With `SyzygyPath` set, the search differs a little even before it reaches a tablebase position.

**Reproducible:** Go 1.27.3 rebuilds both binaries byte for byte from this source; the command is in the README. SHA-256: Linux `ngn` `5cadb94b0f2de8c45fb21020178fdd06b9efdbfb09ef1f5c17e20dea62129379`, Windows `ngn.exe` `d651e7011ea7539db3f3b4838d763a5c0210ddcecc7eedc52e9546c256330db9`, network `a3b04ca8cf9e2724a8f0fbaa202093c0154eb5fa9f10ee4a41faec4743ac3f68`.

GPL-3.0-only. Credits are in NOTICE and docs/THIRD_PARTY.md.
