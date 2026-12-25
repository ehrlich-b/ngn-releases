//go:build amd64 && !purego && !race

package engine

// v2VectorMin is the shortest list given to the vector scan.
const v2VectorMin = 8

// v2BestScore returns the first maximum in a nonempty score range.
func v2BestScore(scores []int32) int {
	if len(scores) < v2VectorMin || !ngnn7HasAVX2 {
		return v2BestScoreGo(scores)
	}
	return v2BestScoreAVX2(&scores[0], len(scores))
}

// v2BestScoreAVX2 needs n >= 8 and reads exactly n scores.
//
//go:noescape
func v2BestScoreAVX2(scores *int32, n int) int
