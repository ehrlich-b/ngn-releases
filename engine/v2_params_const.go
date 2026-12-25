//go:build ngn_candidate && !ngn_tune

package engine

// The release build's V2 parameters. v2_params_var.go has the comments and the tunable form; keep the values equal.
// Constants let the compiler drop disabled branches, turn divisions into multiplications and stop reloading globals.

const (
	v2TTReplaceMiss       = 0
	v2PartialRoot         = 0
	v2SingularTT          = 0
	v2TTSpecial           = 0
	v2RazorBase           = 247
	v2RazorQuad           = 203
	v2RFPDepth            = 9
	v2RFPQuietTT          = 0
	v2RFPMul              = 52
	v2RFPImprove          = 50
	v2RFPWorsen           = 18
	v2RFPCorr             = 0
	v2RFPTtPvMargin       = 0
	v2ComplexRFP          = 0
	v2NMPAllNodes         = 0
	v2NMPStatMul          = 24
	v2NMPStatBase         = 159
	v2NMPBase             = 4
	v2NMPDiv              = 3
	v2NMPEvalDiv          = 193
	v2NMPEvalCap          = 3
	v2NMPVerify           = 14
	v2NMPVerifyFrac       = 11
	v2PCDepth             = 5
	v2PCMargin            = 236
	v2PCImprove           = 43
	v2Cuckoo              = 0
	v2IIRDepth            = 4
	v2IIRPVDepth          = 2
	v2IIRPVDrop           = 0
	v2IIRCutMode          = 0
	v2FDRv2               = 0
	v2RFPCutMiss          = 0
	v2RFPReturn3          = 0
	v2TTPCAll             = 0
	v2TTProbCutMargin     = 0
	v2ParentStatDiv       = 256
	v2ParentStatPrune     = 0
	v2LMPBase             = 4
	v2LMPQuad             = 14
	v2LMPNotImp           = 9
	v2KillerBonus         = 0
	v2CounterBonus        = 0
	v2KillerFutSkip       = 0
	v2QuietFutV2          = 0
	v2ContHistPrune       = 0
	v2ContHistPruneMul    = 4165
	v2FutBase             = 98
	v2FutMul              = 98
	v2FutHistDiv          = 256
	v2FutDepth            = 12
	v2ComplexFut          = 0
	v2HistPrune           = 3800
	v2HistPruneD          = 4
	v2SEEQuiet            = 26
	v2SEENoisy            = 87
	v2SEENoisyH           = 40
	v2NoisySEELmr         = 1
	v2GoodNoisyFP         = 0
	v2GoodCaptFP          = 0
	v2BNFPBase            = 100
	v2BNFPMul             = 80
	v2BNFPDepth           = 6
	v2QuietSEESafeSquares = 0
	v2LmrDepthHist        = 8192
	v2HistPruneLMR        = 0
	v2FullLMRDepth        = 1
	v2SEv2                = 0
	v2SEv2Margin          = 28
	v2SEv2TTPvMargin      = 40
	v2SEDepth             = 6
	v2SEMargin            = 78
	v2SEDouble            = 18
	v2SETriple            = 110
	v2SEMaxDbl            = 8
	v2AlphaRaise          = 1
	v2AlphaRaiseMaxD      = 11
	v2AlphaRaiseDrop      = 1
	v2Optimism            = 0
	v2BadNoisyLMR         = 0
	v2LRQuietBase         = 845
	v2LRQuietMul          = 426
	v2LRNoisyBase         = 150
	v2LRNoisyMul          = 320
	v2LRCut               = 1426
	v2LRTTPv              = 908
	v2LRTTPvGood          = 400
	v2LRPV                = 990
	v2SafeCheckOnly       = 0
	v2LRCheck             = 815
	v2LRImprove           = 525
	v2ThreatLMR           = 0
	v2ThreatLMRInto       = 0
	v2LRTTCapture         = 900
	v2LRCutoffs           = 900
	v2LRHistQuiet         = 18854
	v2LRHistNoisy         = 8000
	v2LRCorr              = 0
	v2ComplexLMR          = 0
	v2L1DeltaLMR          = 0
	v2PostGapLMR          = 512
	v2PostGapMinM         = 3
	v2WinDistLMR          = 512
	v2LRDeeper            = 47
	v2ReDepthSplit        = 0
	v2LRNoTTCutRed        = 1
	v2FullDepthRed        = 0
	v2LMRUpperTT          = 0
	v2LMRCapNewDepth      = 0
	v2LMRCutNoTT          = 0
	v2LMRAllNodeCap       = 0
	v2FailLowTTPv         = 0
	v2TTPvLMRSplit        = 0
	v2LMRPVExclusive      = 0
	v2CutoffsReset        = 0
	v2PriorRedActual      = 0
	v2HistBonusQuad       = 0
	v2HistBonusMul        = 190
	v2HistBonusSub        = 39
	v2HistBonusMax        = 1716
	v2HistMalusQuad       = 0
	v2HistMalusMul        = 219
	v2HistFeedback        = 0
	v2BundleHistory       = 0
	v2BundlePrune         = 0
	v2BundleDepth         = 0
	v2HistMalusSub        = 40
	v2HistMalusMax        = 1500
	v2HistBoostCP         = 100
	v2EvalHistMul         = 6
	v2EvalHistMax         = 1200
	v2CaptValueMul        = 7
	v2GoodNoisyDiv        = 24
	v2ContSplit           = 0
	v2ContWeight3         = 0
	v2ContWeight4         = 512
	v2ContWeight6         = 0
	v2LowPlyWeight        = 0
	v2ClearKillers        = 0
	v2CorrPawn            = 96
	v2CorrNPW             = 64
	v2CorrNPB             = 64
	v2CorrMinor           = 48
	v2CorrMajor           = 48
	v2CorrCont1           = 32
	v2CorrCont2           = 32
	v2CorrMaxCP           = 220
	v2CorrUpdDiv          = 64
	v2CorrContPair        = 256
	v2QFutility           = 161
	v2QSEE                = -30
	v2QAlphaSEE           = 0
	v2QsTTPv              = 0
	v2QLateCaptureLimit   = 2
	v2QCheckEvasionPrune  = 0
	v2AspBase             = 12
	v2AspAvgDiv           = 15000
	v2AspWiden            = 50
	v2FailMedium          = 1
	v2FailMediumW         = 22
	v2Hindsight           = 0
	v2HindsightMargin     = 170
)

// v2FrozenOptions lists the V2 options this build cannot change.
var v2FrozenOptions = []string{
	"V2_TTReplaceMiss",
	"V2_TTSpecial",
	"V2_SingularTT",
	"V2_PartialRoot",
	"V2_RazorBase",
	"V2_RazorQuad",
	"V2_RFPDepth",
	"V2_RFPQuietTT",
	"V2_RFPMul",
	"V2_RFPImprove",
	"V2_RFPWorsen",
	"V2_RFPCorr",
	"V2_RFPTtPvMargin",
	"V2_ComplexRFP",
	"V2_NMPAllNodes",
	"V2_NMPStatMul",
	"V2_NMPStatBase",
	"V2_NMPBase",
	"V2_NMPDiv",
	"V2_NMPEvalDiv",
	"V2_NMPEvalCap",
	"V2_NMPVerify",
	"V2_NMPVerifyFrac",
	"V2_PCDepth",
	"V2_PCMargin",
	"V2_PCImprove",
	"V2_FDRv2",
	"V2_RFPCutMiss",
	"V2_RFPReturn3",
	"V2_TTPCAll",
	"V2_TTProbCutMargin",
	"V2_ParentStatPrune",
	"V2_ParentStatDiv",
	"V2_Cuckoo",
	"V2_IIRDepth",
	"V2_IIRPVDepth",
	"V2_IIRPVDrop",
	"V2_IIRCutMode",
	"V2_LmrDepthHist",
	"V2_HistPruneLMR",
	"V2_FullLMRDepth",
	"V2_LMPBase",
	"V2_LMPQuad",
	"V2_LMPNotImp",
	"V2_KillerBonus",
	"V2_CounterBonus",
	"V2_KillerFutSkip",
	"V2_QuietFutV2",
	"V2_ContHistPrune",
	"V2_ContHistPruneMul",
	"V2_FutBase",
	"V2_FutMul",
	"V2_FutHistDiv",
	"V2_FutDepth",
	"V2_ComplexFut",
	"V2_HistPrune",
	"V2_HistPruneD",
	"V2_SEEQuiet",
	"V2_QuietSEESafeSquares",
	"V2_SEENoisy",
	"V2_SEENoisyH",
	"V2_NoisySEELmr",
	"V2_GoodNoisyFP",
	"V2_GoodCaptFP",
	"V2_BNFPBase",
	"V2_BNFPMul",
	"V2_BNFPDepth",
	"V2_SEv2",
	"V2_SEv2Margin",
	"V2_SEv2TTPvMargin",
	"V2_SEDepth",
	"V2_SEMargin",
	"V2_SEDouble",
	"V2_SETriple",
	"V2_SEMaxDbl",
	"V2_AlphaRaise",
	"V2_AlphaRaiseMaxD",
	"V2_AlphaRaiseDrop",
	"V2_Optimism",
	"V2_BadNoisyLMR",
	"V2_LRQuietBase",
	"V2_LRQuietMul",
	"V2_LRNoisyBase",
	"V2_LRNoisyMul",
	"V2_LRCut",
	"V2_LRTTPv",
	"V2_LRTTPvGood",
	"V2_LRPV",
	"V2_SafeCheckOnly",
	"V2_LRCheck",
	"V2_LRImprove",
	"V2_ThreatLMR",
	"V2_ThreatLMRInto",
	"V2_LRTTCapture",
	"V2_LRCutoffs",
	"V2_LRHistQuiet",
	"V2_LRHistNoisy",
	"V2_LRCorr",
	"V2_ComplexLMR",
	"V2_L1DeltaLMR",
	"V2_PostGapLMR",
	"V2_PostGapMinM",
	"V2_WinDistLMR",
	"V2_LRDeeper",
	"V2_ReDepthSplit",
	"V2_LRNoTTCutRed",
	"V2_FullDepthRed",
	"V2_LMRUpperTT",
	"V2_LMRCapNewDepth",
	"V2_LMRCutNoTT",
	"V2_LMRAllNodeCap",
	"V2_FailLowTTPv",
	"V2_TTPvLMRSplit",
	"V2_LMRPVExclusive",
	"V2_CutoffsReset",
	"V2_PriorRedActual",
	"V2_HistBonusQuad",
	"V2_HistBonusMul",
	"V2_HistBonusSub",
	"V2_HistBonusMax",
	"V2_HistMalusQuad",
	"V2_HistMalusMul",
	"V2_HistFeedback",
	"V2_BundlePrune",
	"V2_BundleHistory",
	"V2_BundleDepth",
	"V2_HistMalusSub",
	"V2_HistMalusMax",
	"V2_HistBoostCP",
	"V2_EvalHistMul",
	"V2_EvalHistMax",
	"V2_CaptValueMul",
	"V2_GoodNoisyDiv",
	"V2_ContSplit",
	"V2_ContWeight3",
	"V2_ContWeight4",
	"V2_ContWeight6",
	"V2_LowPlyWeight",
	"V2_ClearKillers",
	"V2_CorrPawn",
	"V2_CorrNPW",
	"V2_CorrNPB",
	"V2_CorrMinor",
	"V2_CorrMajor",
	"V2_CorrCont1",
	"V2_CorrCont2",
	"V2_CorrContPair",
	"V2_CorrMaxCP",
	"V2_CorrUpdDiv",
	"V2_QFutility",
	"V2_QSEE",
	"V2_QAlphaSEE",
	"V2_QsTTPv",
	"V2_QLateCaptureLimit",
	"V2_QCheckEvasionPrune",
	"V2_AspBase",
	"V2_AspAvgDiv",
	"V2_AspWiden",
	"V2_FailMedium",
	"V2_FailMediumW",
	"V2_Hindsight",
	"V2_HindsightMargin",
}
