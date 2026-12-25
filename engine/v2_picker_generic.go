//go:build !amd64 || purego || race

package engine

// v2BestScore returns the first maximum in a nonempty score range.
func v2BestScore(scores []int32) int { return v2BestScoreGo(scores) }
