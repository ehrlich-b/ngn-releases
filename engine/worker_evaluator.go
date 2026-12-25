package engine

import (
	"errors"
	"fmt"
)

const evaluatorAdapterRevision uint32 = 2

var errWorkerEvaluator = errors.New("invalid worker evaluator state")

type evaluatorBackend uint8

const (
	evaluatorBackendHCE evaluatorBackend = iota
	evaluatorBackendNGNN1
	evaluatorBackendSF17
)

type evaluatorModelIdentity struct {
	backend         evaluatorBackend
	adapterRevision uint32
	hceGeneration   uint64
	network         *NGNN1Network
	pp3wideThreats  *pp3wideThreatWeights
	sf17            *sf17Network
	sf17Scale       float64
	sf17Post        bool
}
type evaluatorModel struct {
	identity evaluatorModelIdentity
}

func (m evaluatorModelIdentity) usesNNUEClockDamping() bool {
	return (NNUERule50 != 0 && m.backend != evaluatorBackendHCE) ||
		(ngp2Rule50 > 0 && m.network != nil && m.network.ngp2 != nil)
}

func hceEvaluatorModel(hceGeneration uint64) evaluatorModel {
	return evaluatorModel{identity: evaluatorModelIdentity{
		backend:         evaluatorBackendHCE,
		adapterRevision: evaluatorAdapterRevision,
		hceGeneration:   hceGeneration,
	}}
}

type workerEvaluator struct {
	model              evaluatorModel
	hce                *hceEvaluator
	nnue               *ngnn1State
	sf17               *sf17Worker
	depth              int
	staticOracle       func(*Position) int
	transitionObserver func(*Position, *workerEvaluator)
	nodeObserver       func() // Optional diagnostics at the exact search node counter.
}

func (m evaluatorModel) newWorker(hce *hceEvaluator) (*workerEvaluator, error) {
	if hce == nil {
		return nil, fmt.Errorf("%w: unsupported backend or missing HCE", errWorkerEvaluator)
	}
	e := &workerEvaluator{model: m, hce: hce}
	switch m.identity.backend {
	case evaluatorBackendHCE:
	case evaluatorBackendNGNN1:
		if !m.identity.network.valid() {
			return nil, fmt.Errorf("%w: missing NGNN1 network", errWorkerEvaluator)
		}
		e.nnue = &ngnn1State{network: m.identity.network}
		file := m.identity.network.fileThreats()
		if file != nil && file != m.identity.pp3wideThreats {
			return nil, errWorkerEvaluator
		}
		if weights := m.identity.pp3wideThreats; weights != nil {
			if !m.identity.network.hasPP3Wide() || (file == nil && !supportedThreatWidth(weights.width)) || weights.width != m.identity.network.hidden || len(weights.weights) != weights.width*pp3wideThreatFeatures {
				return nil, errWorkerEvaluator
			}
			e.nnue.threats = newPP3WideThreatState(m.identity.network, weights)
		}
	case evaluatorBackendSF17:
		if !sf17Available || m.identity.sf17 == nil {
			return nil, fmt.Errorf("%w: missing Stockfish 17 network", errWorkerEvaluator)
		}
		e.sf17 = m.identity.sf17.newWorker()
	default:
		return nil, fmt.Errorf("%w: unsupported backend", errWorkerEvaluator)
	}
	return e, nil
}

func (e *workerEvaluator) Identity() evaluatorModelIdentity {
	if e == nil {
		return evaluatorModelIdentity{}
	}
	return e.model.identity
}

func (e *workerEvaluator) Reset(pos *Position) error {
	if e == nil || pos == nil || e.hce == nil {
		return fmt.Errorf("%w: missing evaluator or root", errWorkerEvaluator)
	}
	e.depth = 0
	if e.nnue != nil {
		e.nnue.reset(pos)
	} else if e.sf17 != nil {
		e.sf17.reset(pos)
	}
	return nil
}

type workerEvalMove struct {
	delta        ngnn1Delta
	threatBefore *Bitboard
	move         Move
}
type workerEvalNull struct{}

func (e *workerEvaluator) PrepareMove(pos *Position, move Move) (workerEvalMove, error) {
	if e == nil {
		return workerEvalMove{}, errWorkerEvaluator
	}
	if e.nnue != nil {
		if pos == nil || !validPiece(move.MovingPiece()) {
			return workerEvalMove{}, errWorkerEvaluator
		}
		if e.nnue.network.version == 5 {
			before := pos.Board
			return workerEvalMove{delta: e.nnue.network.ngnn3MoveDelta(pos, move), threatBefore: &before}, nil
		}
		if e.nnue.network.kingInputs() {
			if e.nnue.compactInput() {
				return workerEvalMove{move: move}, nil
			}
			return workerEvalMove{delta: e.nnue.network.ngnn3MoveDelta(pos, move), move: move}, nil
		}
		return workerEvalMove{delta: ngnn1MoveDelta(move)}, nil
	}
	if e.sf17 != nil {
		if pos == nil || !validPiece(move.MovingPiece()) {
			return workerEvalMove{}, errWorkerEvaluator
		}
		return workerEvalMove{delta: e.sf17.prepare(pos, move)}, nil
	}
	return workerEvalMove{}, nil
}
func (e *workerEvaluator) PushMove(pos *Position, transition workerEvalMove) error {
	if e == nil {
		return errWorkerEvaluator
	}
	e.depth++
	if e.nnue != nil {
		if s := e.nnue.threats; s != nil {
			s.record(e.nnue.network, e.depth, transition.move, pos)
		}
		if e.nnue.network.version == 5 {
			e.nnue.pushNGNN5(e.depth, transition.delta, pos, transition.threatBefore)
		} else if e.nnue.compactInput() && transition.move != EmptyMove {
			e.nnue.recordCompact(e.depth, transition.move, pos)
		} else {
			e.nnue.pushPosition(e.depth, transition.delta, pos)
		}
	} else if e.sf17 != nil {
		e.sf17.push(e.depth, transition.delta, pos)
	}
	e.observeTransition(pos)
	return nil
}
func (e *workerEvaluator) PrepareNull(pos *Position) (workerEvalNull, error) {
	if e == nil {
		return workerEvalNull{}, errWorkerEvaluator
	}
	return workerEvalNull{}, nil
}
func (e *workerEvaluator) PushNull(pos *Position, transition workerEvalNull) error {
	if e == nil {
		return errWorkerEvaluator
	}
	e.depth++
	if e.nnue != nil {
		e.nnue.push(e.depth, ngnn1Delta{})
		if s := e.nnue.threats; s != nil {
			s.record(e.nnue.network, e.depth, EmptyMove, pos)
		}
	} else if e.sf17 != nil {
		e.sf17.push(e.depth, ngnn1Delta{}, pos)
	}
	e.observeTransition(pos)
	return nil
}
func (e *workerEvaluator) Pop() error {
	if e == nil || e.depth == 0 {
		return fmt.Errorf("%w: unbalanced evaluator pop", errWorkerEvaluator)
	}
	e.depth--
	return nil
}
func (e *workerEvaluator) SearchSTM(pos *Position) int {
	if e == nil || pos == nil || e.hce == nil {
		panic(errWorkerEvaluator)
	}
	if e.staticOracle != nil {
		return e.staticOracle(pos)
	}
	if e.nnue != nil {
		n := e.nnue.network
		if n.ngp2 != nil {
			score := e.nnue.evaluateNGP2Position(e.depth, pos, ngp2PsqtPct != 100 || ngp2PosPct != 100)
			if ngp2MatBase > 0 {
				base := int64(ngp2MatBase)
				score = ngp2StaticScore(int64(score) * (base + nonKingMaterial(pos)) / (base + int64(ngp2MatRef)))
			}
			return scaleNNUESearchScore(score, pos)
		}
		return scaleNNUESearchScore(e.nnue.evaluatePosition(e.depth, pos, n), pos)
	}
	if e.sf17 != nil {
		return e.sf17.evaluate(e.depth, pos, e.model.identity.sf17Scale, e.model.identity.sf17Post)
	}
	return e.hce.SearchSTM(pos)
}

func (e *workerEvaluator) ngp2EvalState() *ngp2EvalState {
	if e.nnue == nil || e.staticOracle != nil {
		return nil
	}
	return &e.nnue.ngp2Eval
}

// searchStaticEval damps the NNUE score after the backend has evaluated the
// position, so cached NNUE data remains independent of the halfmove clock.
func (e *workerEvaluator) searchStaticEval(pos *Position) int {
	score := e.SearchSTM(pos)
	if ngp2Rule50 > 0 && e.nnue != nil && e.nnue.network.ngp2 != nil && e.staticOracle == nil {
		budget := int64(ngp2Rule50)
		return ngp2StaticScore(int64(score) * max(0, budget-int64(pos.HalfMoveClock)) / budget)
	}
	if NNUERule50 != 0 && e.model.identity.backend != evaluatorBackendHCE {
		return score * (FiftyMoveDampBudget - int(pos.HalfMoveClock)) / FiftyMoveDampBudget
	}
	return score
}

func (e *workerEvaluator) LegacyUndampedSTM(pos *Position) int {
	if e == nil || pos == nil || e.hce == nil {
		panic(errWorkerEvaluator)
	}
	if e.staticOracle != nil {
		return e.staticOracle(pos)
	}
	if e.nnue != nil || e.sf17 != nil {
		return e.searchStaticEval(pos)
	}
	return e.hce.LegacyUndampedSTM(pos)
}
func (e *workerEvaluator) evaluationDepth() int {
	if e == nil {
		return -1
	}
	return e.depth
}

func (e *workerEvaluator) observeTransition(pos *Position) {
	if e.transitionObserver != nil {
		e.transitionObserver(pos, e)
	}
}

func (e *workerEvaluator) mustPrepareMove(pos *Position, move Move) workerEvalMove {
	transition, err := e.PrepareMove(pos, move)
	if err != nil {
		panic(err)
	}
	return transition
}

// compactMoves reports that a move's evaluator record is the move alone, so the search can skip PrepareMove and the
// copy of its result.
func (e *workerEvaluator) compactMoves() bool {
	return e.nnue != nil && e.nnue.network.version != 5 && e.nnue.network.kingInputs() && e.nnue.compactInput()
}

// pushCompactMove is PushMove for a move already made on pos when compactMoves holds.
func (e *workerEvaluator) pushCompactMove(pos *Position, move Move) {
	e.depth++
	if s := e.nnue.threats; s != nil {
		s.record(e.nnue.network, e.depth, move, pos)
	}
	e.nnue.recordCompact(e.depth, move, pos)
	e.observeTransition(pos)
}

func (e *workerEvaluator) mustPushMadeMove(
	pos *Position,
	transition workerEvalMove,
	move Move,
	undoTag PositionState,
	undoEP Square,
	undoClock uint8,
) {
	if err := e.PushMove(pos, transition); err != nil {
		pos.UnMakeMove(move, undoTag, undoEP, undoClock)
		panic(err)
	}
}

func (e *workerEvaluator) mustPrepareNull(pos *Position) workerEvalNull {
	transition, err := e.PrepareNull(pos)
	if err != nil {
		panic(err)
	}
	return transition
}

func (e *workerEvaluator) mustPushMadeNull(pos *Position, transition workerEvalNull, undoEP Square) {
	if err := e.PushNull(pos, transition); err != nil {
		pos.UnMakeNullMove(undoEP)
		panic(err)
	}
}

func (e *workerEvaluator) mustPop() {
	if err := e.Pop(); err != nil {
		panic(err)
	}
}
