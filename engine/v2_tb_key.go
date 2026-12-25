package engine

// v2TBPlainKey (UCI V2_TBPlainKey) keeps the ordinary hash key when tablebases are loaded. Off, a tablebase folder mixes
// the exact fifty-move counter into the key of every position, so move orders that differ in that counter stop sharing
// entries in the hash table and the evaluation cache. Tablebase scores need no such split: a probe requires a counter of
// zero, and stored scores are ignored for cutoffs from a counter of 90.
var v2TBPlainKey = 0

func init() {
	TunableSearchParams = append(TunableSearchParams, TunableParam{"V2_TBPlainKey", &v2TBPlainKey, 0, 0, 1})
}

// v2ClockKeys reports whether hash keys carry the fifty-move counter in this search.
func (info *SearchInfo) v2ClockKeys() bool {
	return info.evaluator.Identity().usesNNUEClockDamping() || (v2TBPlainKey == 0 && info.rootSearch.syzygy.active())
}
