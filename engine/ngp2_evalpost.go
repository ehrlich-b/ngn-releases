package engine

var (
	ngp2PsqtPct = 85
	ngp2PosPct  = 110
	ngp2MatBase = 0
	ngp2MatRef  = 7800
	ngp2Rule50  = 0
)

func ngp2EvalPostSettings() [5]int {
	return [5]int{ngp2PsqtPct, ngp2PosPct, ngp2MatBase, ngp2MatRef, ngp2Rule50}
}

func ngp2StaticScore(score int64) int {
	return int(max(-ngnn1ScoreLimit, min(ngnn1ScoreLimit, score)))
}

func ngp2BlendScore(positional, psqt int64) int {
	// Both head terms are in native output units. Convert to cp after
	// weighting them, preserving the resolution of small contributions.
	weighted := positional*int64(ngp2PosPct)/100 + psqt*int64(ngp2PsqtPct)/100
	return ngp2StaticScore(weighted / pairedScoreDivisor)
}
