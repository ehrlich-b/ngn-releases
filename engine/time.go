package engine

import (
	"fmt"
	"math"
	"math/bits"
	"time"
)

// TimeControl represents different types of time controls
type TimeControl int

const (
	FixedDepth TimeControl = iota
	FixedTime
	TimePerMove
	Tournament
	Infinite
)

// searchTerminationReason is an opt-in diagnostic classification of the first
// event that decisively ended a search. It is deliberately unexported: ordinary
// engine/UCI operation neither allocates an observer nor emits observer output.
type searchTerminationReason uint8

const (
	searchTerminationNone searchTerminationReason = iota
	searchTerminationSoftAdmission
	searchTerminationSoftAbort
	searchTerminationHardDeadline
	searchTerminationEmergencyReserve
	searchTerminationExternalStop
	searchTerminationNodeCap
	searchTerminationTerminal
	searchTerminationDepthComplete
)

func (reason searchTerminationReason) String() string {
	switch reason {
	case searchTerminationSoftAdmission:
		return "soft-admission"
	case searchTerminationSoftAbort:
		return "soft-abort"
	case searchTerminationHardDeadline:
		return "hard-deadline"
	case searchTerminationEmergencyReserve:
		return "emergency-reserve"
	case searchTerminationExternalStop:
		return "external-stop"
	case searchTerminationNodeCap:
		return "node-cap"
	case searchTerminationTerminal:
		return "terminal"
	case searchTerminationDepthComplete:
		return "depth-complete"
	default:
		return "none"
	}
}

type searchIterationObservation struct {
	Depth              int
	Duration           time.Duration
	CompletedAtElapsed time.Duration
	AspirationAttempts int
}

// searchTerminationObserver is fixed-capacity so enabling the C0 diagnostic
// adds no production hot-path allocation. The observer is worker-private, just
// like TimeManager. Overflow is explicit rather than silently reallocating.
type searchTerminationObserver struct {
	FirstReason       searchTerminationReason
	FirstDepth        int
	FirstElapsed      time.Duration
	Iterations        [MaximumDepth + 1]searchIterationObservation
	IterationCount    int
	IterationOverflow int
}

func (observer *searchTerminationObserver) reset() {
	if observer != nil {
		*observer = searchTerminationObserver{}
	}
}

type timeCheckSite uint8

const (
	timeCheckActiveSearch timeCheckSite = iota
	timeCheckIterationAdmission
	timeCheckHardOnly
)

// TimeManager handles time allocation and management during search
type TimeManager struct {
	timeControl   TimeControl
	allocatedTime time.Duration // Time allocated for this move (the soft target for Tournament)
	softTime      time.Duration // Tournament soft budget: target before starting a new ID iteration
	hardTime      time.Duration // Tournament hard ceiling: never exceeded (the anti-flag guarantee)
	startTime     time.Time
	emergencyTime time.Duration // Reserve time for emergencies
	moveOverhead  time.Duration // Network/GUI overhead per move

	// Tournament time control parameters
	baseTime  time.Duration // Base time available
	increment time.Duration // Increment per move
	movesToGo int           // Moves until next time control

	// Game state for time allocation
	gamePhase   GamePhase
	movesPlayed int
	isEndgame   bool

	// Dynamic adjustment factors
	lastScoreChange    int
	positionComplexity float64

	// Internal rate limiting for frequent time checks
	checkCounter  uint64    // Time-check rate limiter (search goroutine only, non-atomic)
	lastTimeCheck time.Time // Last time we actually checked the clock
	shouldStop    bool      // Cached result of last time check

	// iterationStartTime is set by NewIteration at the top of each iterative
	// deepening depth and used by the soft-stop heuristic to estimate the
	// next iteration's cost. Previously each caller passed time.Now() in this
	// slot, which made iterationTime always ~0 and disabled soft-stop.
	iterationStartTime time.Time
	// lastIterationTime is the wall time the most recently COMPLETED iteration
	// took; the soft-stop projects the next iteration as a multiple of it.
	lastIterationTime time.Duration
	// Two consecutive settled durations sampled on rollover.
	growthPrevious, growthLast time.Duration
	iterationSettled           bool
	// stableIters counts consecutive COMPLETED iterations whose best move was
	// unchanged AND whose aspiration window held on the first attempt — the
	// "the decision is settled" signal read by stabilitySoftFactor. The soft budget
	// shrinks as it climbs (settled → spend less, bank time) and extends while it is
	// low (volatile → spend more), redistributing the bank toward genuinely hard moves.
	// Reset per move and whenever the best move changes or the window breaks (a
	// re-search) — that volatility is the sharpness flag that says "do NOT cut this
	// search short".
	stableIters int
	// bestMoveNodeFraction is the share of search nodes spent inside the best
	// move's subtree at the latest completed iteration (T1e),
	// fed by ReportCompletedIteration from the root loop. A high share means the
	// best move dominated the tree (a confident decision → shrink the soft target
	// via nodeEffortFactor); a low share means the search had to spread effort
	// across rival moves (contested → extend it). Zero means "no completed
	// iteration yet", which nodeEffortFactor maps to a neutral 1.0. Reset per move.
	bestMoveNodeFraction float64
	scoreTime            wave2ScoreTime

	// now is injectable so admission-time accounting and setup expiry are
	// deterministic in lifecycle tests. It is immutable while a manager is in use.
	now func() time.Time

	// observer is nil in ordinary play. Tests and bounded diagnostics may attach
	// one to record the first decisive stop and completed-iteration timings.
	observer *searchTerminationObserver
}

// GamePhase represents the current phase of the game
type GamePhase int

const (
	Opening GamePhase = iota
	Middlegame
	Endgame
)

// NewTimeManager creates a new time manager
func NewTimeManager() *TimeManager {
	return newTimeManager(time.Now)
}

const (
	minMoveOverheadMilliseconds = 0
	maxMoveOverheadMilliseconds = 5000
)

// SetMoveOverhead configures the fixed per-move reserve in milliseconds.
// TimeManager is worker-private and must be idle while it is reconfigured.
func (tm *TimeManager) SetMoveOverhead(milliseconds int) error {
	if milliseconds < minMoveOverheadMilliseconds || milliseconds > maxMoveOverheadMilliseconds {
		return fmt.Errorf("move overhead %dms outside [%d,%d]", milliseconds, minMoveOverheadMilliseconds, maxMoveOverheadMilliseconds)
	}
	tm.moveOverhead = time.Duration(milliseconds) * time.Millisecond
	return nil
}

func newTimeManager(now func() time.Time) *TimeManager {
	if now == nil {
		now = time.Now
	}
	return &TimeManager{
		timeControl:   FixedDepth,
		emergencyTime: 100 * time.Millisecond, // Reserve 100ms
		moveOverhead:  50 * time.Millisecond,  // 50ms overhead
		now:           now,
	}
}

// SetTimeControl configures the time manager for different time controls.
func (tm *TimeManager) SetTimeControl(params SearchParams, isWhite bool) {
	tm.SetTimeControlAt(params, isWhite, tm.nowTime())
}

// SetTimeControlAt configures a move whose clock began when go was received.
// Setup and worker creation therefore consume the same budget as the search.
func (tm *TimeManager) SetTimeControlAt(params SearchParams, isWhite bool, start time.Time) {
	tm.startTime = start
	tm.lastTimeCheck = tm.startTime
	tm.shouldStop = false
	tm.iterationStartTime = time.Time{} // Cleared until NewIteration is called
	tm.lastIterationTime = 0
	tm.resetIterationGrowth()
	tm.stableIters = 0
	tm.bestMoveNodeFraction = 0
	tm.scoreTime.reset()
	tm.checkCounter = 0
	if tm.observer != nil {
		tm.observer.reset()
	}

	// Determine time control type and allocate time accordingly
	if params.Infinite {
		tm.timeControl = Infinite
		tm.allocatedTime = time.Hour * 24 // Effectively infinite
	} else if params.MoveTime > 0 || params.HasMoveTime {
		tm.timeControl = TimePerMove
		tm.allocatedTime = time.Duration(params.MoveTime) * time.Millisecond
	} else if params.Depth > 0 && !params.HasClock && params.WhiteTime == 0 && params.BlackTime == 0 {
		tm.timeControl = FixedDepth
		tm.allocatedTime = time.Second * 30 // Max 30 seconds for fixed depth
	} else {
		// Tournament time control
		tm.timeControl = Tournament

		var myTime, myInc int
		if isWhite {
			myTime = params.WhiteTime
			myInc = params.WhiteInc
		} else {
			myTime = params.BlackTime
			myInc = params.BlackInc
		}

		tm.baseTime = time.Duration(myTime) * time.Millisecond
		tm.increment = time.Duration(myInc) * time.Millisecond
		tm.movesToGo = params.MovesToGo

		// Tournament computes its own soft/hard budgets (with built-in safety) and
		// returns; the shared cap/overhead below is for the simpler modes only.
		tm.computeTournamentLimits()
		return
	}

	// Non-tournament modes (TimePerMove/FixedDepth/Infinite): account for overhead.
	// (Tournament returned above with its own remaining-relative caps.) There is no
	// global cap: "go movetime N" searches N ms (less overhead), not at most 30 s.
	tm.allocatedTime = tm.ensureSafeTimeAllocation()
}

func (tm *TimeManager) setSearchTerminationObserver(observer *searchTerminationObserver) {
	tm.observer = observer
	if observer != nil {
		observer.reset()
	}
}

func (tm *TimeManager) observeTermination(reason searchTerminationReason, depth int, elapsed time.Duration) {
	observer := tm.observer
	if observer == nil || observer.FirstReason != searchTerminationNone {
		return
	}
	observer.FirstReason = reason
	observer.FirstDepth = depth
	observer.FirstElapsed = elapsed
}

func (tm *TimeManager) observeControlTermination(reason searchTerminationReason, depth int) {
	if tm.observer == nil {
		return
	}
	tm.observeTermination(reason, depth, tm.nowTime().Sub(tm.startTime))
}

func (tm *TimeManager) observeCompletedIteration(depth, attempts int) {
	observer := tm.observer
	if observer == nil || tm.iterationStartTime.IsZero() {
		return
	}
	now := tm.nowTime()
	record := searchIterationObservation{
		Depth:              depth,
		Duration:           now.Sub(tm.iterationStartTime),
		CompletedAtElapsed: now.Sub(tm.startTime),
		AspirationAttempts: attempts,
	}
	if observer.IterationCount < len(observer.Iterations) {
		observer.Iterations[observer.IterationCount] = record
		observer.IterationCount++
		return
	}
	observer.IterationOverflow++
}

// computeTournamentLimits sets the soft and hard per-move budgets from an
// increment-aware, remaining-relative formula. The old allocation stacked
// game-phase × complexity × score × time multipliers on top of an even share,
// so it could plan several× a sustainable per-move slice and bleed the bank far
// faster than the increment refilled. This version is sustainable at any clock:
//   - soft = (usable bank / moves-to-go) + 0.8·increment  — the normal target;
//     spending ~the increment each move keeps the bank roughly flat.
//   - hard = min(4·soft, 0.3·usable bank)                 — the rare critical-move
//     ceiling; the 0.3 cap means one move can never blow the bank (anti-flag).
func (tm *TimeManager) computeTournamentLimits() {
	moves := tm.tournamentMovesRemaining()
	// Reserve so we never plan into the emergency buffer or the GUI/move overhead.
	usable := tm.baseTime - tm.emergencyTime - tm.moveOverhead
	if usable < 0 {
		usable = 0
	}
	uf := float64(usable)

	even := uf / moves
	if tmMoveShare != 100 && tm.movesToGo > 0 {
		// Spend more than an even share early in a control, but plan more than 30% of the bank only where the even share does.
		even = min(even*float64(tmMoveShare)/100, max(even, 0.3*uf))
	}
	soft := even + (float64(tuneSoftIncrementPercent)/100)*float64(tm.increment)
	hard := math.Min(soft*float64(tuneHardSoftMultiplier), uf*(float64(tuneHardBankPercent)/100))
	if hard < soft {
		hard = soft // tiny banks: don't let the 0.3 cap fall below the soft target
	}

	tm.softTime = time.Duration(soft)
	tm.hardTime = time.Duration(hard)
	if floor := tm.minSearchTime(); tm.hardTime < floor {
		tm.hardTime = floor
		if tm.softTime < floor {
			tm.softTime = floor
		}
	}
	if timeManagementOptionsEnabled() {
		// Neither the increment credited after the move nor the minimum search
		// can be spent if it is outside the remaining bank after overhead.
		bank := max(0, tm.baseTime-tm.moveOverhead)
		tm.hardTime = min(tm.hardTime, bank)
		tm.softTime = min(tm.softTime, tm.hardTime)
	}
	tm.allocatedTime = tm.softTime // the normal per-move target (hard is the rare ceiling)
}

// tmSoftMidSearch (UCI TMSoftMidSearch) applies the soft-budget projection inside a running iteration too (1, the
// 0.4.0 behavior, which can abandon a started iteration) or only when admitting the next one (0: a started
// iteration runs on to the hard limit). Under A/B for 0.5.0 (12/1).
var tmSoftMidSearch = 1

func init() {
	TunableSearchParams = append(TunableSearchParams, TunableParam{"TMSoftMidSearch", &tmSoftMidSearch, 1, 0, 1})
}

// minSearchTime is the least a clocked move searches, even when the bank is already inside the emergency and overhead
// reserves: a few milliseconds reach depth 5-8, while stopping at once leaves the UCI layer's first-legal-move
// fallback. It never exceeds a quarter of the bank.
func (tm *TimeManager) minSearchTime() time.Duration {
	return min(5*time.Millisecond, tm.baseTime/4)
}

// tmMovesLeft (UCI TMMovesLeft) picks the moves-left estimate used when the GUI sends no movestogo. 0 is the 0.4.0
// estimate: phase targets of 30, 25 and 20 moves minus the moves played, floored at 10, so from about move 15 every move
// may plan a tenth of the bank, which drains a sudden-death clock early. 1 plans over a horizon that shrinks from 40
// moves to 25 by move 30 and stays there. Under A/B for 0.5.0 (12/1).
const incrementAwareMovesLeft = 2

// tmMoveShare (UCI TMMoveShare) is the soft budget of a move in percent of an even share of the bank, when the GUI sends
// movestogo. Searches usually end before their soft budget, so at 100 the unspent time piles up for the last moves before
// the control: in 300 games at 40 moves in 450 s NGN spent 94 s on its first ten moves and 150 s on moves 31 to 40, while
// the five opponents averaged 143 s and 58 s.
var tmMoveShare = 100

var (
	tmMovesLeft       = 0
	tmMovesLeftMode   = 0
	tmIncKneePct      = 1
	tmCumulativeNodes = 1
)

func init() {
	TunableSearchParams = append(TunableSearchParams,
		TunableParam{"TMMovesLeft", &tmMovesLeft, 0, 0, 1},
		TunableParam{"TMMovesLeftMode", &tmMovesLeftMode, 0, 0, incrementAwareMovesLeft},
		TunableParam{"TMIncKneePct", &tmIncKneePct, 1, 1, 100},
		TunableParam{"TMCumulativeNodes", &tmCumulativeNodes, 1, 0, 1},
		TunableParam{"TMMoveShare", &tmMoveShare, 100, 50, 300},
	)
}

func timeManagementOptionsEnabled() bool {
	return tmMovesLeftMode == incrementAwareMovesLeft || tmCumulativeNodes != 0 ||
		tmSoftMinPct != defaultSoftMinPct || tmSoftMaxPct != defaultSoftMaxPct ||
		tmSoftProjPct != defaultSoftProjPct
}

func (tm *TimeManager) tournamentMovesRemaining() float64 {
	if tm.movesToGo > 0 {
		return float64(tm.movesToGo)
	}
	legacy := float64(tm.estimateMovesRemaining())
	if tmMovesLeftMode != incrementAwareMovesLeft {
		return legacy
	}
	suddenDeath := float64(tm.suddenDeathMovesRemaining())
	if tm.increment <= 0 {
		return suddenDeath
	}
	if tm.baseTime <= 0 {
		return legacy
	}
	// At the knee or above, use the legacy horizon. Below it, blend linearly
	// toward the longer sudden-death horizon as the increment approaches zero.
	weight := min(1, 100*float64(tm.increment)/(float64(tm.baseTime)*float64(tmIncKneePct)))
	return suddenDeath + weight*(legacy-suddenDeath)
}

func (tm *TimeManager) suddenDeathMovesRemaining() int {
	return max(25, 40-tm.movesPlayed/2)
}

// estimateMovesRemaining estimates how many moves are left in the game
func (tm *TimeManager) estimateMovesRemaining() int {
	if tmMovesLeft == 1 {
		return tm.suddenDeathMovesRemaining()
	}
	// Be much more optimistic about remaining moves to allow more thinking time
	remaining := 40 - tm.movesPlayed // Assume shorter games for better time usage
	switch tm.gamePhase {
	case Opening:
		remaining = 30 - tm.movesPlayed // Shorter estimate in opening
	case Middlegame:
		remaining = 25 - tm.movesPlayed // Focus time on critical middle game
	case Endgame:
		remaining = 20 - tm.movesPlayed // Endgame needs precise calculation
	}

	// Never estimate more than 40 moves remaining, even early in game
	if remaining > 40 {
		remaining = 40
	}
	// Always assume at least 10 moves remaining for safety
	if remaining < 10 {
		remaining = 10
	}

	return remaining
}

// ensureSafeTimeAllocation ensures we don't allocate too much time
func (tm *TimeManager) ensureSafeTimeAllocation() time.Duration {
	if tm.timeControl == Tournament {
		// Scale maximum allocation with available time
		var maxAllocation time.Duration
		if tm.baseTime > time.Minute*10 {
			// With lots of time, can use up to 1/2 of remaining time
			maxAllocation = tm.baseTime / 2
		} else if tm.baseTime > time.Minute*5 {
			// With moderate time, use up to 2/5 of remaining time
			maxAllocation = tm.baseTime * 2 / 5
		} else {
			// With little time, be conservative - 1/3 of remaining time
			maxAllocation = tm.baseTime / 3
		}
		if tm.allocatedTime > maxAllocation {
			tm.allocatedTime = maxAllocation
		}

		// Always keep emergency reserve
		if tm.allocatedTime > tm.baseTime-tm.emergencyTime {
			tm.allocatedTime = tm.baseTime - tm.emergencyTime
		}
	}

	// A fixed move time gives up the overhead, but never more than half of
	// itself, so that a longer movetime never searches for less.
	if tm.timeControl == TimePerMove {
		tm.allocatedTime = max(tm.allocatedTime-tm.moveOverhead, tm.allocatedTime/2)
		return tm.allocatedTime
	}

	// Account for move overhead
	if tm.allocatedTime > tm.moveOverhead {
		tm.allocatedTime -= tm.moveOverhead
	}

	return tm.allocatedTime
}

// ShouldStopSearch determines if search should stop based on time
// This method can be called frequently without performance penalty - it uses
// internal rate limiting to only do expensive time checks every N calls
func (tm *TimeManager) resetIterationGrowth() {
	tm.growthPrevious, tm.growthLast = 0, 0
	tm.iterationSettled = false
}

// NewIteration is called by iterative deepening at the top of each new depth
// so the soft-stop heuristic can measure how long the current iteration took
// and project the next one. Without this, ShouldStopSearch's nextIterationEstimate
// would be zero.
func (tm *TimeManager) NewIteration() {
	// Record how long the iteration that just finished took, so the soft-stop can
	// project the next one. NewIteration runs at the top of each ID depth, so when
	// called for depth N the previous (N-1) iteration's elapsed is measured here.
	if !tm.iterationStartTime.IsZero() {
		tm.lastIterationTime = tm.nowTime().Sub(tm.iterationStartTime)
	}
	if tmIterationGrowth != 0 && tm.timeControl == Tournament && tm.movesToGo > 1 {
		tm.growthPrevious, tm.growthLast = tm.growthLast, 0
		if tm.iterationSettled && tm.lastIterationTime > 0 {
			tm.growthLast = tm.lastIterationTime
		}
		tm.iterationSettled = false
	}
	tm.iterationStartTime = tm.nowTime()
}

// ReportCompletedIteration feeds the root's per-iteration signals to the time
// manager: the decision-stability flags (T1b) and the best-move node fraction
// (T1e). A completed iteration that kept the same best move AND held its aspiration
// window on the first try means the choice is settling, so stableIters climbs and
// shouldStopTournamentSearch shrinks the soft budget. Any best-move change or window
// break (a fail-high/fail-low re-search) resets it — that volatility is exactly when
// the search must NOT be cut short. nodeEffortFactor uses the best move's node
// share from the final aspiration attempt, or from the whole search when
// TMCumulativeNodes is enabled.
//
// completedScore is optional for callers without an exact root score. An omitted
// score is unknown and breaks the score trend; aspiration bounds must never be
// passed here. A successful re-search supplies its final in-window score even
// when windowHeldFirstTry is false.
func (tm *TimeManager) ReportCompletedIteration(bestMoveChanged, windowHeldFirstTry bool, bestMoveNodeFraction float64, completedScore ...int) {
	tm.scoreTime.report(completedScore)
	tm.bestMoveNodeFraction = bestMoveNodeFraction
	tm.iterationSettled = !bestMoveChanged && windowHeldFirstTry
	if bestMoveChanged || !windowHeldFirstTry {
		tm.stableIters = 0
		return
	}
	tm.stableIters++
}

// Soft-budget stability scaling (T1b). stabilitySoftFactor maps the
// consecutive-stable-iteration count (stableIters, maintained by
// ReportCompletedIteration) to the multiplier the tournament soft stop applies to
// softTime. It starts at stabilitySoftMax while the decision is volatile
// (stableIters == 0) and decays by stabilitySoftSlope per settled iteration, floored
// at the configured stability floor — so a churning root extends the soft target and a settled one
// shrinks it and banks the difference for later hard moves. It is symmetric about 1.0
// (crossover at stableIters == 3 with these constants), NOT the one-sided shrink
// removed 2026-06-03. Only the soft target flexes; the hard ceiling, the emergency
// floor, and the next-iteration projection never do, so this cannot raise flag risk.
const (
	stabilitySoftMax   = 1.30 // volatile (stableIters==0): extend the soft target
	stabilitySoftMin   = 0.85 // settled: shrink it and bank the time for harder moves
	stabilitySoftSlope = 0.10 // decay per stable iteration (1.0 crossover at stableIters==3)
)

func (tm *TimeManager) stabilitySoftFactor(floor float64) float64 {
	// stableIters is >= 0, so the factor starts at the max and only decreases; only the
	// lower clamp is needed.
	return max(floor, stabilitySoftMax-stabilitySoftSlope*float64(tm.stableIters))
}

// Soft-budget node-effort scaling (T1e, the Stockfish-style third time signal).
// nodeEffortFactor maps bestMoveNodeFraction — the share of nodes spent inside
// the best move's subtree (maintained by
// ReportCompletedIteration) — to the multiplier the tournament soft stop applies to
// softTime. When the best move owns most of the tree the decision is confident, so
// the factor shrinks the soft target toward nodeEffortMin and banks the time; when the
// search had to spread nodes across rival moves the position is contested, so it
// extends the target toward nodeEffortMax. The map is linear in (1 - fraction):
//
//	factor = nodeEffortMin + (nodeEffortMax - nodeEffortMin)*(1 - fraction)
//
// which already lands in [nodeEffortMin, nodeEffortMax] for fraction in [0,1] (the
// crossover to 1.0 is at fraction == 0.625 with these constants; the explicit clamp is
// a guard). fraction == 0 means "no completed iteration yet" → neutral 1.0, so the
// first iteration and every non-tournament search are unaffected. Like T1b this only
// flexes the soft target; the hard ceiling, the emergency floor, and the
// next-iteration projection never do, so it cannot raise flag risk.
const (
	nodeEffortMin = 0.85 // best move dominates the tree (fraction→1): confident, shrink the soft target
	nodeEffortMax = 1.25 // best move is a small share (fraction→0): contested, extend the soft target
)

func (tm *TimeManager) nodeEffortFactor() float64 {
	f := tm.bestMoveNodeFraction
	if f <= 0 {
		return 1.0 // no completed iteration yet (or a degenerate one): stay neutral
	}
	if f > 1 {
		f = 1
	}
	factor := nodeEffortMin + (nodeEffortMax-nodeEffortMin)*(1.0-f)
	if factor < nodeEffortMin {
		factor = nodeEffortMin
	}
	if factor > nodeEffortMax {
		factor = nodeEffortMax
	}
	return factor
}

// Bounds on the combined stability, node-effort and completed-score factors.
const (
	defaultSoftMinPct  = 72
	defaultSoftMaxPct  = 140
	defaultSoftProjPct = 100
)

var (
	tmSoftMinPct  = defaultSoftMinPct
	tmSoftMaxPct  = defaultSoftMaxPct
	tmSoftProjPct = defaultSoftProjPct
)

var tmIterationGrowth int

func init() {
	TunableSearchParams = append(TunableSearchParams,
		TunableParam{"TMIterationGrowth", &tmIterationGrowth, 0, 0, 1},
		TunableParam{"TMSoftMinPct", &tmSoftMinPct, defaultSoftMinPct, 0, 100},
		TunableParam{"TMSoftMaxPct", &tmSoftMaxPct, defaultSoftMaxPct, 100, 300},
		TunableParam{"TMSoftProjPct", &tmSoftProjPct, defaultSoftProjPct, 0, 100},
	)
}

func (tm *TimeManager) tournamentSoftTime() time.Duration {
	minimum := float64(tmSoftMinPct) / 100
	stabilityFloor := stabilitySoftMin
	if minimum < float64(defaultSoftMinPct)/100 {
		// Let settled positions reach the lower composed floor when the best move owns the tree.
		stabilityFloor = minimum / nodeEffortMin
	}
	composed := tm.stabilitySoftFactor(stabilityFloor) * tm.nodeEffortFactor() * tm.scoreTime.factor()
	composed = min(max(composed, minimum), float64(tmSoftMaxPct)/100)
	soft := time.Duration(float64(tm.softTime) * composed)
	if timeManagementOptionsEnabled() {
		soft = min(soft, tm.hardTime)
	}
	return soft
}

func (tm *TimeManager) ShouldStopSearch(depth int) bool {
	return tm.shouldStopSearchAt(depth, timeCheckActiveSearch)
}

func (tm *TimeManager) shouldStopSearchAt(depth int, site timeCheckSite) bool {
	// Plain counter: only the search goroutine calls this, and SetTimeControl's
	// reset happens-before the goroutine launch — the old atomic.AddUint64 was a
	// per-node RMW bought for nothing (single-threaded search).
	tm.checkCounter++

	return tm.checkSearchTime(depth, site, tm.checkCounter%1024 == 0)
}

func (tm *TimeManager) checkSearchTime(depth int, site timeCheckSite, due bool) bool {
	growth := site == timeCheckIterationAdmission && tmIterationGrowth != 0 &&
		tm.timeControl == Tournament && tm.movesToGo > 1 &&
		tm.growthPrevious > 0 && tm.growthLast > tm.growthPrevious
	if tm.shouldStop || due || growth {
		now := tm.nowTime()
		elapsed := now.Sub(tm.startTime)
		if !tm.shouldStop && !due {
			// Between ordinary polls, only the new soft projection can stop admission.
			if tm.tournamentStopReason(depth, elapsed) == searchTerminationNone &&
				tm.tournamentStopReasonWithGrowth(depth, elapsed, true) == searchTerminationSoftAbort {
				tm.shouldStop = true
				tm.observeTermination(searchTerminationSoftAdmission, depth, elapsed)
			}
			return tm.shouldStop
		}
		tm.lastTimeCheck = now

		switch tm.timeControl {
		case FixedDepth:
			tm.shouldStop = false // Time doesn't matter for fixed depth
		case Infinite:
			tm.shouldStop = false // Never stop for infinite search
		case TimePerMove, FixedTime:
			// Hard time limit - stop when time is up
			tm.shouldStop = elapsed >= tm.allocatedTime
			if tm.shouldStop {
				tm.observeTermination(searchTerminationHardDeadline, depth, elapsed)
			}
		case Tournament:
			budgetDepth := depth
			if site == timeCheckHardOnly {
				budgetDepth = 0
			}
			reason := tm.tournamentStopReasonWithGrowth(budgetDepth, elapsed, growth)
			if reason == searchTerminationSoftAbort && site == timeCheckActiveSearch && tmSoftMidSearch == 0 {
				reason = searchTerminationNone // a started iteration runs on to the hard limit
			}
			tm.shouldStop = reason != searchTerminationNone
			if reason == searchTerminationSoftAbort && site == timeCheckIterationAdmission {
				reason = searchTerminationSoftAdmission
			}
			if tm.shouldStop {
				tm.observeTermination(reason, depth, elapsed)
			}
		}
	}

	return tm.shouldStop
}

// shouldStopTournamentSearch decides, from the soft/hard budgets set by
// computeTournamentLimits, whether to stop searching. The OLD version layered
// absolute minThinkTime (0.5-8s) and minDepth (4-12) floors that ignored the bank
// — the bullet-killers that forced spending a fixed wall-time regardless of how
// little time was left. This version is purely bank-relative.
func (tm *TimeManager) shouldStopTournamentSearch(depth int, elapsed time.Duration) bool {
	return tm.tournamentStopReason(depth, elapsed) != searchTerminationNone
}

func (tm *TimeManager) tournamentStopReason(depth int, elapsed time.Duration) searchTerminationReason {
	return tm.tournamentStopReasonWithGrowth(depth, elapsed, false)
}

// iterationGrowthForecast is called with last > previous > 0. The result fits
// in uint64 because it is at most twice the largest positive time.Duration.
func iterationGrowthForecast(last, previous uint64) uint64 {
	if last >= 2*previous {
		return 2 * last
	}
	hi, lo := bits.Mul64(last, last)
	forecast, _ := bits.Div64(hi, lo, previous)
	return forecast
}

func (tm *TimeManager) tournamentStopReasonWithGrowth(depth int, elapsed time.Duration, growth bool) searchTerminationReason {
	// Hard ceiling — never exceeded. computeTournamentLimits caps this at 30% of the
	// usable bank, so a single move can never flag us (the anti-flag guarantee).
	if elapsed >= tm.hardTime {
		return searchTerminationHardDeadline
	}
	// Emergency: down to the reserve, stop regardless of the budget arithmetic, once the minimum search is spent.
	if tm.baseTime-elapsed <= tm.emergencyTime && elapsed >= tm.minSearchTime() {
		return searchTerminationEmergencyReserve
	}
	// Always finish at least one iteration so the move is real (never a depth-0
	// blunder); the search's clock-interrupt guard keeps the last completed depth
	// if a later iteration is cut off mid-flight.
	if depth < 1 {
		return searchTerminationNone
	}
	// Project the next iteration against the soft target for this position.
	soft := tm.tournamentSoftTime()
	if tm.lastIterationTime == 0 {
		if elapsed >= soft {
			return searchTerminationSoftAbort
		}
		return searchTerminationNone
	}
	if growth {
		forecast := iterationGrowthForecast(uint64(tm.growthLast), uint64(tm.growthPrevious))
		pct := uint64(tmSoftProjPct)
		projected := forecast/100*pct + forecast%100*pct/100
		remaining := soft - elapsed
		if remaining < 0 || projected > uint64(remaining) {
			return searchTerminationSoftAbort
		}
		return searchTerminationNone
	}
	// Scale nanoseconds with integer rounding, without multiplying the full duration.
	pct := time.Duration(tmSoftProjPct)
	projected := tm.lastIterationTime/100*pct + tm.lastIterationTime%100*pct/100
	if projected > soft-elapsed {
		return searchTerminationSoftAbort
	}
	return searchTerminationNone
}

// UpdateGameState updates the time manager with current game state
func (tm *TimeManager) UpdateGameState(movesPlayed int, lastScore, currentScore int, position *Position) {
	tm.movesPlayed = movesPlayed / 2 // D2: movesPlayed is a ply count (uci.go:411); halve to full-moves so the full-move constants in estimateMovesRemaining/determineGamePhase aren't decremented 2x too fast (was front-loading the clock, moves ~8-15)
	tm.lastScoreChange = currentScore - lastScore

	// Determine game phase
	tm.gamePhase = tm.determineGamePhase(position)

	// Calculate position complexity
	tm.positionComplexity = tm.calculatePositionComplexity(position)
}

// determineGamePhase determines the current game phase
func (tm *TimeManager) determineGamePhase(position *Position) GamePhase {
	if position == nil {
		return Middlegame // Default
	}

	// Count material to determine phase
	totalMaterial := 0
	queens := PopCount(position.Board.PieceOccupancy(WhiteQueen)) + PopCount(position.Board.PieceOccupancy(BlackQueen))
	rooks := PopCount(position.Board.PieceOccupancy(WhiteRook)) + PopCount(position.Board.PieceOccupancy(BlackRook))
	minors := PopCount(position.Board.PieceOccupancy(WhiteBishop)) + PopCount(position.Board.PieceOccupancy(BlackBishop)) +
		PopCount(position.Board.PieceOccupancy(WhiteKnight)) + PopCount(position.Board.PieceOccupancy(BlackKnight))

	totalMaterial = queens*9 + rooks*5 + minors*3

	if tm.movesPlayed < 15 && totalMaterial > 60 {
		return Opening
	} else if totalMaterial < 20 {
		return Endgame
	}

	return Middlegame
}

// calculatePositionComplexity calculates a complexity score for the position
func (tm *TimeManager) calculatePositionComplexity(position *Position) float64 {
	if position == nil {
		return 0.5 // Default complexity
	}

	allPiecesBitboard := position.Board.WhiteOccupancy() | position.Board.BlackOccupancy()
	totalPieces := PopCount(allPiecesBitboard)
	if totalPieces == 0 {
		return 0.0
	}

	complexity := 0.0

	// Piece count: middlegame (15-25 pieces) is most complex, opening and endgame less so.
	// Triangle peak at 20 pieces.
	pieceCountFactor := 1.0 - math.Abs(float64(totalPieces)-20.0)/20.0
	if pieceCountFactor < 0 {
		pieceCountFactor = 0
	}
	complexity += pieceCountFactor * 0.3

	// More piece-type variety = more complex
	pieceTypes := 0
	for _, piece := range []Piece{WhiteQueen, BlackQueen, WhiteRook, BlackRook,
		WhiteBishop, BlackBishop, WhiteKnight, BlackKnight} {
		if PopCount(position.Board.PieceOccupancy(piece)) > 0 {
			pieceTypes++
		}
	}
	complexity += float64(pieceTypes) / 8.0 * 0.3

	return math.Min(complexity, 1.0)
}

// GetTimeControlString returns a string describing the current time control
func (tm *TimeManager) GetTimeControlString() string {
	switch tm.timeControl {
	case FixedDepth:
		return "Fixed Depth"
	case FixedTime:
		return "Fixed Time"
	case TimePerMove:
		return "Time Per Move"
	case Tournament:
		return "Tournament"
	case Infinite:
		return "Infinite"
	}
	return "Unknown"
}

// GetAllocatedTime returns the time allocated for the current move
func (tm *TimeManager) GetAllocatedTime() time.Duration {
	return tm.allocatedTime
}

// GetElapsedTime returns the time elapsed since search started
func (tm *TimeManager) GetElapsedTime() time.Duration {
	return tm.nowTime().Sub(tm.startTime)
}

// SetupDeadlineExceeded is a direct, unrated hard-deadline check used around
// pre-search setup. Fixed-depth and infinite searches have no wall-clock setup
// deadline. Tournament setup uses the existing hard ceiling; it does not alter
// the soft iteration policy.
func (tm *TimeManager) SetupDeadlineExceeded() bool {
	elapsed := tm.GetElapsedTime()
	switch tm.timeControl {
	case TimePerMove, FixedTime:
		if elapsed >= tm.allocatedTime {
			tm.observeTermination(searchTerminationHardDeadline, 0, elapsed)
			return true
		}
		return false
	case Tournament:
		if elapsed >= tm.hardTime {
			tm.observeTermination(searchTerminationHardDeadline, 0, elapsed)
			return true
		}
		if tm.baseTime-elapsed <= tm.emergencyTime && elapsed >= tm.minSearchTime() {
			tm.observeTermination(searchTerminationEmergencyReserve, 0, elapsed)
			return true
		}
		return false
	default:
		return false
	}
}

func (tm *TimeManager) nowTime() time.Time {
	if tm.now == nil {
		return time.Now()
	}
	return tm.now()
}

// IsEmergencyTime returns true if we're in emergency time
func (tm *TimeManager) IsEmergencyTime() bool {
	if tm.timeControl != Tournament {
		return false
	}

	elapsed := tm.nowTime().Sub(tm.startTime)
	remaining := tm.baseTime - elapsed

	return remaining <= tm.emergencyTime*2 // Emergency when 2x emergency time left
}
