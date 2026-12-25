//go:build !ngn_candidate || ngn_tune

package engine

// Keep every value here equal to the one in v2_params_const.go.

var (
	// Transposition table.
	v2TTReplaceMiss = 0 // a new key can always take the least valuable way
	v2PartialRoot   = 0 // play the best root move found in an iteration the clock cut short
	v2SingularTT    = 0 // a singular search leaves out the hash move, so it is not a node without one
	v2TTSpecial     = 0 // also try castling, double-push, promotion and en-passant TT moves first

	// Node-entry pruning.
	v2RazorBase     = 247 // razoring: eval + base + quad*d*d < alpha, confirmed by qsearch
	v2RazorQuad     = 203
	v2RFPDepth      = 9  // reverse futility only at d <= this
	v2RFPQuietTT    = 0  // allow reverse futility with a quiet TT move
	v2RFPMul        = 52 // cp per ply (v1's tuned ReverseFutilityMargin is 57)
	v2RFPImprove    = 50 // subtracted when improving
	v2RFPWorsen     = 18 // subtracted when the opponent's eval is worsening
	v2RFPCorr       = 0  // cp per 256 of |correction| added to the margin (uncertainty)
	v2RFPTtPvMargin = 0  // positive values allow non-PV TT-PV nodes with an extra margin in cp
	v2ComplexRFP    = 0  // cp per 256 of |NGP2 positional score| added to the margin
	v2NMPAllNodes   = 0  // also try null moves at non-PV nodes without an expected cutoff
	v2NMPStatMul    = 24 // NMP needs static >= beta - mul*d + base
	v2NMPStatBase   = 159
	v2NMPBase       = 4 // R = base + d/div + min((eval-beta)/evaldiv, cap)
	v2NMPDiv        = 3
	v2NMPEvalDiv    = 193
	v2NMPEvalCap    = 3
	v2NMPVerify     = 14 // verify null-move cutoffs at d >= this
	v2NMPVerifyFrac = 11 // verification disables null moves until ply + (depth-R)*this/16
	v2PCDepth       = 5
	v2PCMargin      = 236
	v2PCImprove     = 43
	v2Cuckoo        = 0
	v2IIRDepth      = 4
	v2IIRPVDepth    = 2
	v2IIRPVDrop     = 0
	v2IIRCutMode    = 0

	v2FDRv2           = 0
	v2RFPCutMiss      = 0
	v2RFPReturn3      = 0
	v2TTPCAll         = 0
	v2TTProbCutMargin = 0 // shallow TT lower-bound cutoff above beta, in cp
	v2ParentStatDiv   = 256
	v2ParentStatPrune = 0 // use the history score of the move that led to the node

	// Move-loop pruning.
	v2LMPBase       = 4 // late-move pruning: moveCount >= base + d*d*quad/16, times notImp/16 when not improving
	v2LMPQuad       = 14
	v2LMPNotImp     = 9
	v2KillerBonus   = 0
	v2CounterBonus  = 0
	v2KillerFutSkip = 0

	v2QuietFutV2       = 0 // 1: prune one quiet and raise the bound, 2: skip remaining quiets
	v2ContHistPrune    = 0
	v2ContHistPruneMul = 4165

	v2FutBase     = 98 // quiet futility on lmrDepth: eval + base + mul*lmrDepth + hist/div <= alpha
	v2FutMul      = 98
	v2FutHistDiv  = 256
	v2FutDepth    = 12
	v2ComplexFut  = 0    // cp per 256 of |NGP2 positional score| added to the margin
	v2HistPrune   = 3800 // quiet with combined history < -this*d at d <= v2HistPruneD is skipped
	v2HistPruneD  = 4
	v2SEEQuiet    = 26 // quiet SEE < -this*lmrDepth^2 is skipped
	v2SEENoisy    = 87 // noisy SEE < -this*d - captHist/v2SEENoisyH is skipped
	v2SEENoisyH   = 40
	v2NoisySEELmr = 1   // use the noisy move's pruning depth for SEE
	v2GoodNoisyFP = 0   // use reduced-depth futility on individual non-checking good captures
	v2GoodCaptFP  = 0   // separate futility margin for good captures without promotion
	v2BNFPBase    = 100 // bad-noisy futility: eval + captured + base + mul*d <= alpha ends the loop
	v2BNFPMul     = 80
	v2BNFPDepth   = 6

	v2QuietSEESafeSquares = 0

	v2LmrDepthHist = 8192 // quiet history divisor for the pruning depth
	v2HistPruneLMR = 0    // use the quiet pruning depth for history pruning
	v2FullLMRDepth = 1    // include node and TT-capture reductions in the quiet pruning depth

	// Singular extensions.
	v2SEv2           = 0
	v2SEv2Margin     = 28
	v2SEv2TTPvMargin = 40
	v2SEDepth        = 6
	v2SEMargin       = 78 // sBeta = ttScore - margin*d/64
	v2SEDouble       = 18 // double extension when score < sBeta - this (non-PV)
	v2SETriple       = 110
	v2SEMaxDbl       = 8 // cap on double+ extensions along one path
	v2AlphaRaise     = 1 // 1: after alpha is raised at 2 < d < maxD, later moves search fewer plies
	v2AlphaRaiseMaxD = 11
	v2AlphaRaiseDrop = 1
	v2Optimism       = 0

	// Late-move reductions, all in 1/1024 ply.
	v2BadNoisyLMR   = 0   // use the quiet LMR table for captures from the bad-noisy stage
	v2LRQuietBase   = 845 // quiet table: base + mul*ln(d)*ln(m)
	v2LRQuietMul    = 426
	v2LRNoisyBase   = 150
	v2LRNoisyMul    = 320
	v2LRCut         = 1426 // more reduction at cut nodes
	v2LRTTPv        = 908  // less at ttPv nodes
	v2LRTTPvGood    = 400  // and this much less again when the TT score beat alpha with enough depth
	v2LRPV          = 990
	v2SafeCheckOnly = 0   // require nonnegative SEE for quiet-check pruning and LMR exemptions
	v2LRCheck       = 815 // less for moves that give check (instead of extending them)
	v2LRImprove     = 525 // more when not improving
	v2ThreatLMR     = 0   // reduce quiets into lesser-piece attacks and give half back when escaping
	v2ThreatLMRInto = 0   // add reduction for quiets onto squares attacked by lesser pieces
	v2LRTTCapture   = 900 // more for quiets when the TT move is a capture
	v2LRCutoffs     = 900 // more when the child line already produced 3+ cutoffs
	v2LRHistQuiet   = 18854
	v2LRHistNoisy   = 8000
	v2LRCorr        = 0   // less per 256 of |correction| (uncertain eval reduces less)
	v2ComplexLMR    = 0   // less per 256 of |NGP2 positional score|
	v2L1DeltaLMR    = 0   // less per 256 of two-ply NGP2 L1 change
	v2PostGapLMR    = 512 // more reduction per 128 cp below alpha in the best searched score
	v2PostGapMinM   = 3   // first move eligible for the posterior-gap reduction
	v2WinDistLMR    = 512 // more reduction per 128 cp below alpha in the node evaluation
	v2LRDeeper      = 47  // after a good LMR re-search: go one deeper when score > best + this + 2*newDepth
	v2ReDepthSplit  = 0   // keep re-search depth adjustments local to the zero-window search
	v2LRNoTTCutRed  = 1   // zero-window full-depth searches at cut nodes without a TT move drop one ply
	v2FullDepthRed  = 0   // reduction threshold for dropping a ply on the non-LMR zero-window path

	v2LMRUpperTT = 0 // more reduction when a non-PV node has an upper TT bound at or below alpha

	v2LMRCapNewDepth = 0 // cap an LMR probe at the unreduced depth
	v2LMRCutNoTT     = 0 // extra reduction at a cut node without a TT move
	v2LMRAllNodeCap  = 0 // cap probes at newDepth, with one extra ply for cut nodes and PV nodes without a best move
	v2FailLowTTPv    = 0 // inherit TT-PV from the parent at deep fail-low nodes
	v2TTPvLMRSplit   = 0 // apply independent TT-PV score and depth adjustments
	v2LMRPVExclusive = 0 // at PV nodes omit the base TT-PV reduction adjustment
	v2CutoffsReset   = 0 // 0: reset child at entry; 1: also before moves; 2: reset grandchild at entry
	v2PriorRedActual = 0 // record the clamped whole-ply reduction for hindsight

	// Histories (int16 tables, gravity updates).
	v2HistBonusQuad = 0
	v2HistBonusMul  = 190
	v2HistBonusSub  = 39
	v2HistBonusMax  = 1716
	v2HistMalusQuad = 0
	v2HistMalusMul  = 219
	v2HistFeedback  = 0
	v2BundleHistory = 0
	v2BundlePrune   = 0
	v2BundleDepth   = 0
	v2HistMalusSub  = 40
	v2HistMalusMax  = 1500
	v2HistBoostCP   = 100 // a cutoff beyond beta + this counts one ply deeper
	v2EvalHistMul   = 6   // eval-delta history: bonus = clamp(-(eval+prevEval)*mul, -max, max)
	v2EvalHistMax   = 1200
	v2CaptValueMul  = 7 // noisy order: mul*captured value + captHist
	v2GoodNoisyDiv  = 24
	v2ContSplit     = 0   // 1: capture, 2: capture and check, 3: also update cont4 after LMR
	v2ContWeight3   = 0   // ply-3 continuation history weight, /1024
	v2ContWeight4   = 512 // ply-4 continuation history weight, /1024
	v2ContWeight6   = 0   // ply-6 continuation history weight, /1024
	v2LowPlyWeight  = 0   // near-root history weight, /1024
	v2ClearKillers  = 0   // reset killers for new searches, games and grandchild nodes

	// Correction history.
	v2CorrPawn   = 96 // table weights, /1024 (11/30 7:55 PM: /64 units at 4.75x total were ~20x too strong)
	v2CorrNPW    = 64
	v2CorrNPB    = 64
	v2CorrMinor  = 48
	v2CorrMajor  = 48
	v2CorrCont1  = 32
	v2CorrCont2  = 32
	v2CorrMaxCP  = 220 // clamp on the total correction, cp
	v2CorrUpdDiv = 64  // update step = clamp(diff*16*d/div); 11/30 9:08 PM: div 64 +225 vs v1 at 20k (8: broken, 32: +177, 128: +213)

	v2CorrContPair = 256 // correction weight for the last two moves together, /1024

	// Quiescence.
	v2QFutility = 161
	v2QSEE      = -30
	v2QAlphaSEE = 0 // require enough exchange gain to reach alpha from the futility base
	v2QsTTPv    = 0 // keep the probed PV mark when writing a quiescence result

	v2QLateCaptureLimit  = 2
	v2QCheckEvasionPrune = 0 // skip losing quiet evasions after finding a non-mated score

	// Root.
	v2AspBase     = 12
	v2AspAvgDiv   = 15000
	v2AspWiden    = 50 // percent added to delta after each fail
	v2FailMedium  = 1  // 1: non-PV beta cutoffs return (best*d*16 + beta*w) / (d*16 + w)
	v2FailMediumW = 22

	// Hindsight depth adjustment (off until measured).
	v2Hindsight       = 0
	v2HindsightMargin = 170
)

// v2FrozenOptions lists the options a build compiled to constants; this build keeps them all tunable.
var v2FrozenOptions []string

func init() {
	params := []TunableParam{
		{"V2_TTReplaceMiss", &v2TTReplaceMiss, 0, 0, 1},
		{"V2_TTSpecial", &v2TTSpecial, 0, 0, 1},
		{"V2_SingularTT", &v2SingularTT, 0, 0, 1},
		{"V2_PartialRoot", &v2PartialRoot, 0, 0, 1},
		{"V2_RazorBase", &v2RazorBase, 247, 0, 1000},
		{"V2_RazorQuad", &v2RazorQuad, 203, 0, 1000},
		{"V2_RFPDepth", &v2RFPDepth, 9, 0, 16},
		{"V2_RFPQuietTT", &v2RFPQuietTT, 0, 0, 1},
		{"V2_RFPMul", &v2RFPMul, 52, 10, 200},
		{"V2_RFPImprove", &v2RFPImprove, 50, 0, 200},
		{"V2_RFPWorsen", &v2RFPWorsen, 18, 0, 100},
		{"V2_RFPCorr", &v2RFPCorr, 0, 0, 256},
		{"V2_RFPTtPvMargin", &v2RFPTtPvMargin, 0, 0, 300},
		{"V2_ComplexRFP", &v2ComplexRFP, 0, -256, 256},
		{"V2_NMPAllNodes", &v2NMPAllNodes, 0, 0, 1},
		{"V2_NMPStatMul", &v2NMPStatMul, 24, 0, 100},
		{"V2_NMPStatBase", &v2NMPStatBase, 159, 0, 600},
		{"V2_NMPBase", &v2NMPBase, 4, 1, 8},
		{"V2_NMPDiv", &v2NMPDiv, 3, 1, 8},
		{"V2_NMPEvalDiv", &v2NMPEvalDiv, 193, 50, 600},
		{"V2_NMPEvalCap", &v2NMPEvalCap, 3, 0, 8},
		{"V2_NMPVerify", &v2NMPVerify, 14, 6, 40},
		{"V2_NMPVerifyFrac", &v2NMPVerifyFrac, 11, 4, 16},
		{"V2_PCDepth", &v2PCDepth, 5, 3, 12},
		{"V2_PCMargin", &v2PCMargin, 236, 50, 500},
		{"V2_PCImprove", &v2PCImprove, 43, 0, 200},
		{"V2_FDRv2", &v2FDRv2, 0, 0, 1},
		{"V2_RFPCutMiss", &v2RFPCutMiss, 0, 0, 1},
		{"V2_RFPReturn3", &v2RFPReturn3, 0, 0, 1},
		{"V2_TTPCAll", &v2TTPCAll, 0, 0, 1},
		{"V2_TTProbCutMargin", &v2TTProbCutMargin, 0, 0, 1000},
		{"V2_ParentStatPrune", &v2ParentStatPrune, 0, 0, 1},
		{"V2_ParentStatDiv", &v2ParentStatDiv, 256, 64, 2048},
		{"V2_Cuckoo", &v2Cuckoo, 0, 0, 1},
		{"V2_IIRDepth", &v2IIRDepth, 4, 2, 10},
		{"V2_IIRPVDepth", &v2IIRPVDepth, 2, 0, 10},
		{"V2_IIRPVDrop", &v2IIRPVDrop, 0, 0, 3},
		{"V2_IIRCutMode", &v2IIRCutMode, 0, 0, 1},
		{"V2_LmrDepthHist", &v2LmrDepthHist, 8192, 0, 65536},
		{"V2_HistPruneLMR", &v2HistPruneLMR, 0, 0, 1},
		{"V2_FullLMRDepth", &v2FullLMRDepth, 1, 0, 1},
		{"V2_LMPBase", &v2LMPBase, 4, 0, 40},
		{"V2_LMPQuad", &v2LMPQuad, 14, 4, 64},
		{"V2_LMPNotImp", &v2LMPNotImp, 9, 0, 32},
		{"V2_KillerBonus", &v2KillerBonus, 0, 0, 1 << 20},
		{"V2_CounterBonus", &v2CounterBonus, 0, 0, 1 << 20},
		{"V2_KillerFutSkip", &v2KillerFutSkip, 0, 0, 1},
		{"V2_QuietFutV2", &v2QuietFutV2, 0, 0, 2},
		{"V2_ContHistPrune", &v2ContHistPrune, 0, 0, 1},
		{"V2_ContHistPruneMul", &v2ContHistPruneMul, 4165, 0, 20000},
		{"V2_FutBase", &v2FutBase, 98, 0, 400},
		{"V2_FutMul", &v2FutMul, 98, 20, 300},
		{"V2_FutHistDiv", &v2FutHistDiv, 256, 16, 1024},
		{"V2_FutDepth", &v2FutDepth, 12, 1, 20},
		{"V2_ComplexFut", &v2ComplexFut, 0, -256, 256},
		{"V2_HistPrune", &v2HistPrune, 3800, 0, 20000},
		{"V2_HistPruneD", &v2HistPruneD, 4, 0, 10},
		{"V2_SEEQuiet", &v2SEEQuiet, 26, 0, 200},
		{"V2_QuietSEESafeSquares", &v2QuietSEESafeSquares, 0, 0, 1},
		{"V2_SEENoisy", &v2SEENoisy, 87, 0, 300},
		{"V2_SEENoisyH", &v2SEENoisyH, 40, 8, 256},
		{"V2_NoisySEELmr", &v2NoisySEELmr, 1, 0, 1},
		{"V2_GoodNoisyFP", &v2GoodNoisyFP, 0, 0, 1},
		{"V2_GoodCaptFP", &v2GoodCaptFP, 0, 0, 400},
		{"V2_BNFPBase", &v2BNFPBase, 100, 0, 500},
		{"V2_BNFPMul", &v2BNFPMul, 80, 0, 300},
		{"V2_BNFPDepth", &v2BNFPDepth, 6, 0, 16},
		{"V2_SEv2", &v2SEv2, 0, 0, 1},
		{"V2_SEv2Margin", &v2SEv2Margin, 28, 0, 200},
		{"V2_SEv2TTPvMargin", &v2SEv2TTPvMargin, 40, 0, 200},
		{"V2_SEDepth", &v2SEDepth, 6, 4, 12},
		{"V2_SEMargin", &v2SEMargin, 78, 16, 400},
		{"V2_SEDouble", &v2SEDouble, 18, 0, 200},
		{"V2_SETriple", &v2SETriple, 110, 0, 400},
		{"V2_SEMaxDbl", &v2SEMaxDbl, 8, 0, 32},
		{"V2_AlphaRaise", &v2AlphaRaise, 1, 0, 1},
		{"V2_AlphaRaiseMaxD", &v2AlphaRaiseMaxD, 11, 3, 40},
		{"V2_AlphaRaiseDrop", &v2AlphaRaiseDrop, 1, 1, 2},
		{"V2_Optimism", &v2Optimism, 0, 0, 150},
		{"V2_BadNoisyLMR", &v2BadNoisyLMR, 0, 0, 1},
		{"V2_LRQuietBase", &v2LRQuietBase, 845, -1024, 3072},
		{"V2_LRQuietMul", &v2LRQuietMul, 426, 100, 1024},
		{"V2_LRNoisyBase", &v2LRNoisyBase, 150, -1024, 3072},
		{"V2_LRNoisyMul", &v2LRNoisyMul, 320, 50, 1024},
		{"V2_LRCut", &v2LRCut, 1426, 0, 4096},
		{"V2_LRTTPv", &v2LRTTPv, 908, 0, 4096},
		{"V2_LRTTPvGood", &v2LRTTPvGood, 400, 0, 2048},
		{"V2_LRPV", &v2LRPV, 990, 0, 4096},
		{"V2_SafeCheckOnly", &v2SafeCheckOnly, 0, 0, 1},
		{"V2_LRCheck", &v2LRCheck, 815, 0, 4096},
		{"V2_LRImprove", &v2LRImprove, 525, 0, 2048},
		{"V2_ThreatLMR", &v2ThreatLMR, 0, 0, 2048},
		{"V2_ThreatLMRInto", &v2ThreatLMRInto, 0, 0, 2048},
		{"V2_LRTTCapture", &v2LRTTCapture, 900, 0, 4096},
		{"V2_LRCutoffs", &v2LRCutoffs, 900, 0, 4096},
		{"V2_LRHistQuiet", &v2LRHistQuiet, 18854, 2000, 64000},
		{"V2_LRHistNoisy", &v2LRHistNoisy, 8000, 1000, 64000},
		{"V2_LRCorr", &v2LRCorr, 0, 0, 1024},
		{"V2_ComplexLMR", &v2ComplexLMR, 0, -1024, 1024},
		{"V2_L1DeltaLMR", &v2L1DeltaLMR, 0, -1024, 1024},
		{"V2_PostGapLMR", &v2PostGapLMR, 512, 0, 2048},
		{"V2_PostGapMinM", &v2PostGapMinM, 3, 2, 8},
		{"V2_WinDistLMR", &v2WinDistLMR, 512, 0, 2048},
		{"V2_LRDeeper", &v2LRDeeper, 47, 0, 200},
		{"V2_ReDepthSplit", &v2ReDepthSplit, 0, 0, 1},
		{"V2_LRNoTTCutRed", &v2LRNoTTCutRed, 1, 0, 1},
		{"V2_FullDepthRed", &v2FullDepthRed, 0, 0, 8192},
		{"V2_LMRUpperTT", &v2LMRUpperTT, 0, 0, 2048},
		{"V2_LMRCapNewDepth", &v2LMRCapNewDepth, 0, 0, 1},
		{"V2_LMRCutNoTT", &v2LMRCutNoTT, 0, 0, 2048},
		{"V2_LMRAllNodeCap", &v2LMRAllNodeCap, 0, 0, 1},
		{"V2_FailLowTTPv", &v2FailLowTTPv, 0, 0, 1},
		{"V2_TTPvLMRSplit", &v2TTPvLMRSplit, 0, 0, 1},
		{"V2_LMRPVExclusive", &v2LMRPVExclusive, 0, 0, 1},
		{"V2_CutoffsReset", &v2CutoffsReset, 0, 0, 2},
		{"V2_PriorRedActual", &v2PriorRedActual, 0, 0, 1},
		{"V2_HistBonusQuad", &v2HistBonusQuad, 0, 0, 100},
		{"V2_HistBonusMul", &v2HistBonusMul, 190, 0, 600},
		{"V2_HistBonusSub", &v2HistBonusSub, 39, 0, 400},
		{"V2_HistBonusMax", &v2HistBonusMax, 1716, 200, 4000},
		{"V2_HistMalusQuad", &v2HistMalusQuad, 0, 0, 100},
		{"V2_HistMalusMul", &v2HistMalusMul, 219, 0, 1000},
		{"V2_HistFeedback", &v2HistFeedback, 0, 0, 1},
		{"V2_BundlePrune", &v2BundlePrune, 0, 0, 1023},
		{"V2_BundleHistory", &v2BundleHistory, 0, 0, 255},
		{"V2_BundleDepth", &v2BundleDepth, 0, 0, 1023},
		{"V2_HistMalusSub", &v2HistMalusSub, 40, 0, 400},
		{"V2_HistMalusMax", &v2HistMalusMax, 1500, 200, 4000},
		{"V2_HistBoostCP", &v2HistBoostCP, 100, 0, 500},
		{"V2_EvalHistMul", &v2EvalHistMul, 6, 0, 40},
		{"V2_EvalHistMax", &v2EvalHistMax, 1200, 0, 4000},
		{"V2_CaptValueMul", &v2CaptValueMul, 7, 1, 32},
		{"V2_GoodNoisyDiv", &v2GoodNoisyDiv, 24, 4, 128},
		{"V2_ContSplit", &v2ContSplit, 0, 0, 3},
		{"V2_ContWeight3", &v2ContWeight3, 0, 0, 1024},
		{"V2_ContWeight4", &v2ContWeight4, 512, 0, 1024},
		{"V2_ContWeight6", &v2ContWeight6, 0, 0, 1024},
		{"V2_LowPlyWeight", &v2LowPlyWeight, 0, 0, 4096},
		{"V2_ClearKillers", &v2ClearKillers, 0, 0, 1},
		{"V2_CorrPawn", &v2CorrPawn, 96, 0, 1024},
		{"V2_CorrNPW", &v2CorrNPW, 64, 0, 1024},
		{"V2_CorrNPB", &v2CorrNPB, 64, 0, 1024},
		{"V2_CorrMinor", &v2CorrMinor, 48, 0, 1024},
		{"V2_CorrMajor", &v2CorrMajor, 48, 0, 1024},
		{"V2_CorrCont1", &v2CorrCont1, 32, 0, 1024},
		{"V2_CorrCont2", &v2CorrCont2, 32, 0, 1024},
		{"V2_CorrContPair", &v2CorrContPair, 256, 0, 1024},
		{"V2_CorrMaxCP", &v2CorrMaxCP, 220, 0, 600},
		{"V2_CorrUpdDiv", &v2CorrUpdDiv, 64, 1, 512},
		{"V2_QFutility", &v2QFutility, 161, 0, 500},
		{"V2_QSEE", &v2QSEE, -30, -300, 100},
		{"V2_QAlphaSEE", &v2QAlphaSEE, 0, 0, 1},
		{"V2_QsTTPv", &v2QsTTPv, 0, 0, 1},
		{"V2_QLateCaptureLimit", &v2QLateCaptureLimit, 2, 0, 8},
		{"V2_QCheckEvasionPrune", &v2QCheckEvasionPrune, 0, 0, 1},
		{"V2_AspBase", &v2AspBase, 12, 4, 60},
		{"V2_AspAvgDiv", &v2AspAvgDiv, 15000, 2000, 100000},
		{"V2_AspWiden", &v2AspWiden, 50, 10, 200},
		{"V2_FailMedium", &v2FailMedium, 1, 0, 1},
		{"V2_FailMediumW", &v2FailMediumW, 22, 0, 64},
		{"V2_Hindsight", &v2Hindsight, 0, 0, 1},
		{"V2_HindsightMargin", &v2HindsightMargin, 170, 0, 600},
	}
	TunableSearchParams = append(TunableSearchParams, params...)
}
