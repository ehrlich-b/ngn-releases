package engine

func (s *v2State) penalizePriorMove(ply, depth int, ttCutoff bool) {
	if v2HistFeedback == 0 || ply == 0 {
		return
	}
	move := s.fr(ply).move
	if move == EmptyMove || !v2Quiet(move) {
		return
	}

	prev := s.fr(ply - 1)
	if ttCutoff {
		// SF17 search.cpp, early TT cutoff: penalize an early quiet move from the previous ply.
		if prev.moveCount > 2 {
			return
		}
		depth++
	} else if prev.moveCount != 1+b2i(prev.ttHit) {
		// SF17 search.cpp, update_all_stats: penalize an early quiet refutation.
		return
	}
	s.updateContinuation(ply-1, move, -v2HistMalus(depth), true)
}

func (s *v2State) updateFailLowHistory(pos *Position, ply, depth, score int, ttMove Move, allNode bool) {
	f := s.fr(ply)
	if v2HistFeedback != 0 && f.moveCount > 1 && !allNode && ttMove != EmptyMove {
		// SF17 search.cpp, fail-low TT-move bonus: give main history a quarter of the stat bonus.
		v2Gravity(s.mainEntryDirect(pos, pos.Turn(), ttMove), v2HistBonus(depth)/4)
	}
	if ply == 0 || f.mainHist == nil {
		return
	}

	bonus := v2HistBonus(depth)
	if v2HistFeedback == 0 {
		v2Gravity(f.mainHist, bonus/2)
		s.updateCont(ply-1, f.move, bonus/2)
		return
	}

	// SF17 search.cpp, fail-low countermove bonus: scale by context and the prior move's stat score.
	prev := s.fr(ply - 1)
	context := 122*b2i(depth > 5) + 39*b2i(!allNode) + 165*b2i(prev.moveCount > 8)
	context += 107 * b2i(!f.inCheck && f.staticEval != v2NoEval && score <= f.staticEval-47)
	context += 134 * b2i(!prev.inCheck && prev.staticEval != v2NoEval && score <= -prev.staticEval-44)
	context += max(-94, min(304, -int(f.statScore)/100))
	reward := bonus * max(0, context)
	v2Gravity(f.mainHist, reward/180)
	s.updateContinuation(ply-1, f.move, reward/116, true)
	v2Gravity(&s.hist.pawn[s.pawnBucket(pos)][f.move.MovingPiece()][f.move.Destination()], reward/25)
}

func (s *v2State) updateNodeHistories(pos *Position, p *v2Picker, ply, depth, alpha, beta, score int, bestMove, ttMove Move, pvNode, cutNode bool) {
	f := s.fr(ply)
	if score <= alpha {
		s.updateFailLowHistory(pos, ply, depth, score, ttMove, !pvNode && !cutNode)
		return
	}

	betaCutoff := score >= beta
	// SF17 search.cpp, search's final update_all_stats call: also learn from a best move at exact PV nodes.
	exactPV := v2HistFeedback != 0 && pvNode && !betaCutoff
	if bestMove == EmptyMove || (!betaCutoff && !exactPV) {
		return
	}

	bonusDepth := depth + b2i(score > beta+v2HistBoostCP)
	bonus, malus := v2HistBonus(bonusDepth), v2HistMalus(bonusDepth)
	if v2Quiet(bestMove) {
		if exactPV || f.moveCount != 1 || depth > 3 {
			policy := v2BundleHistory & (v2AFour | v2ASix)
			s.updateQuietWithPolicy(p, pos, ply, bestMove, bonus, policy)
			quiets := p.quiets[:p.nQuiets]
			quietMalus := malus
			if v2BundleHistory&v2AList != 0 {
				// A full buffer can omit the winner.
				losers := 0
				for _, move := range quiets {
					if move != bestMove {
						losers++
					}
				}
				quietMalus = max(0, malus-16*max(0, losers-1))
			}
			rank := 0
			for _, move := range quiets {
				if move == bestMove {
					continue
				}
				step := quietMalus
				if v2BundleHistory&v2ARank != 0 {
					step = step * 8 / (8 + rank)
				}
				s.updateQuietWithPolicy(p, pos, ply, move, -step, policy)
				rank++
			}
		}
		if betaCutoff {
			f.killerStore = bestMove
			if pm := f.move; pm != EmptyMove {
				s.hist.counter[pm.MovingPiece()][pm.Destination()] = bestMove
			}
		}
	} else {
		s.updateCapture(bestMove, bonus)
	}
	if betaCutoff {
		s.penalizePriorMove(ply, depth, false)
	}
	noisyMalus := malus
	if betaCutoff && v2BundleHistory&v2ANoisy != 0 {
		noisyMalus = min(1500, max(0, malus+(90-6*f.moveCount)*v2HistLimit/8985))
	}
	for _, move := range p.noisy[:p.nNoisy] {
		if move != bestMove {
			s.updateCapture(move, -noisyMalus)
		}
	}
}
