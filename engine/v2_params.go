package engine

// Search v2 parameters. Every margin and coefficient of the v2 searcher lives in v2_params_var.go, registered as a UCI
// spin named V2_<Name> so a tuner can move all of them together. The release build (ngn_candidate without ngn_tune)
// compiles the same values as constants from v2_params_const.go instead; TestV2ParamsFilesAgree holds the two files
// together. Tests take the variables' addresses, so `go test -tags=ngn_candidate` also needs ngn_tune. Starting values are ngn's own: v1's tuned analogue where
// one exists, otherwise a round number chosen from the table ranges it works against.

// SearchV2 selects the v2 searcher (1, the default since 0.5.0) or the v1 searcher (0).
var SearchV2 = 1

// V2_BundleDepth controls independent probe and verification policies.
const (
	v2CAllIIR = 1 << iota
	v2CTTPV
	v2CDepthBase
	v2CCorrRelief
	v2CNoisyHist
	v2CNoisyNode
	v2CRetryGap
	v2CExtraPly
	v2CRetryCredit
	v2CRecover
)

// V2_BundleHistory combines independent ordering and feedback experiments.
const (
	v2AMain = 1 << iota
	v2AReply
	v2APawn
	v2AFour
	v2ASix
	v2AList
	v2ARank
	v2ANoisy

	v2AOrder = v2AMain | v2AReply | v2APawn | v2AFour | v2ASix
)

// V2_BundlePrune selects evaluation and pruning policies independently of history.
const (
	v2BPairFour = 1 << iota
	v2BCorrMix
	v2BShortVeto
	v2BQuietSEE
	v2BRFPTrend
	v2BNullDepth
	v2BPCFocus
	v2BPCFloor
	v2BPCFour
	v2BPCImprove
)

func init() {
	TunableSearchParams = append(TunableSearchParams, TunableParam{"SearchV2", &SearchV2, 1, 0, 1})
}
