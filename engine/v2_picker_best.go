package engine

// v2BestScoreGo returns the first maximum in a nonempty score range.
func v2BestScoreGo(scores []int32) int {
	best, bestScore := 0, scores[0]
	for i, score := range scores[1:] {
		if score > bestScore {
			best, bestScore = i+1, score
		}
	}
	return best
}
