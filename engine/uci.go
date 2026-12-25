package engine

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ehrlich-b/ngn/internal/syzygy"
)

type uciSearchState uint8

const (
	uciSearchIdle uciSearchState = iota
	uciSearchPrepared
	uciSearchRunning
	uciSearchStopping
)

type uciSearchSession struct {
	id                uint64
	done              chan struct{}
	cancelOnce        sync.Once
	completeOnce      sync.Once
	cancelled         chan struct{}
	resultOnce        sync.Once
	threadReceiptOnce sync.Once
	holdBestMove      bool
	ponderHit         chan struct{}

	receivedAt        time.Time
	params            SearchParams
	rootSource        *Position
	root              *Position
	legalMoves        []Move
	fallback          Move
	expired           bool // the clock ran out during setup
	timeManager       *TimeManager
	movesPlayed       int
	lastScore         int
	debugMode         bool
	allowResignation  bool
	copyPosition      func(*Position) *Position
	ownBook           bool
	configuredThreads int
	searchV2          bool
	rootSearch        rootSearchOptions

	outputMu sync.Mutex
	suppress atomic.Bool
}

func (s *uciSearchSession) cancel(searcher *SearchEngine) {
	s.cancelOnce.Do(func() {
		searcher.RequestStop()
		close(s.cancelled)
	})
}

func (s *uciSearchSession) isCancelled() bool {
	select {
	case <-s.cancelled:
		return true
	default:
		return false
	}
}

func (s *uciSearchSession) suppressOutput() {
	s.suppress.Store(true)
}

// Wait after search and setup have released their resources. For infinite
// searches ponderHit is nil, so only cancellation can release the result.
func (s *uciSearchSession) waitForBestMove() {
	if s.holdBestMove {
		select {
		case <-s.cancelled:
		case <-s.ponderHit:
		}
	}
}

type uciSessionWriter struct {
	session *uciSearchSession
	w       io.Writer
}

func (w *uciSessionWriter) Write(p []byte) (int, error) {
	w.session.outputMu.Lock()
	defer w.session.outputMu.Unlock()
	if w.session.suppress.Load() {
		return len(p), nil
	}
	return w.w.Write(p)
}

func (w *uciSessionWriter) sendMessage(uci *UCIEngine, message string) {
	w.session.outputMu.Lock()
	defer w.session.outputMu.Unlock()
	if w.session.suppress.Load() {
		return
	}
	uci.rawUCILogger.Printf("<<< %s", message)
	fmt.Fprintln(w.w, message)
}

// UCI Engine represents the UCI interface for the chess engine
type UCIEngine struct {
	position                *Position
	searcher                *SearchEngine
	lifecycleMu             sync.Mutex
	searchState             uciSearchState
	activeSearch            *uciSearchSession
	nextSearchID            uint64
	debugMode               bool
	engineName              string
	engineAuthor            string
	version                 string
	threadScheduler         func(int)
	timeManager             *TimeManager
	movesPlayed             int
	lastScore               int
	debugLogger             *log.Logger
	rawUCILogger            *log.Logger
	allowResignation        bool
	now                     func() time.Time
	copyPosition            func(*Position) *Position
	evaluatorConfig         uciEvaluatorConfig
	startupDefaults         uciEvaluatorDefaults
	startupOwnBook          bool
	researchEvaluatorLocked bool
	ownBook                 bool
	syzygy                  syzygyOptions
	multiPV                 int
	embeddedNet             *NGNN1Network
	advertiseTunables       bool

	// Set by tests before use to observe the receive on a session's done channel.
	beforeSearchDone func(*uciSearchSession, <-chan struct{})
}

const defaultUCIMoveOverheadMilliseconds = 100

func newUCITimeManager() *TimeManager {
	tm := NewTimeManager()
	tm.scoreTime.enabled = acceptedOptionDefaults["W2ScoreTime"] == 1
	if err := tm.SetMoveOverhead(defaultUCIMoveOverheadMilliseconds); err != nil {
		panic(err)
	}
	return tm
}

// NewUCIEngine creates a new UCI engine instance
func NewUCIEngine() *UCIEngine {
	// Set up debug logging to file in executable directory
	execPath, err := os.Executable()
	if err != nil {
		execPath = "./ngn" // fallback
	}
	execDir := filepath.Dir(execPath)
	// Debug logs are opt-in via NGN_DEBUG_LOG: they're append-only and unbounded
	// and reached multi-GB during long gauntlet/SPRT runs. Default to io.Discard so
	// a background run can't fill the disk (and never leak debug text onto stdout,
	// which is the UCI protocol channel). The loggers stay valid either way.
	var logW, rawW io.Writer = io.Discard, io.Discard
	if os.Getenv("NGN_DEBUG_LOG") != "" {
		if f, e := os.OpenFile(filepath.Join(execDir, "ngn_debug.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666); e == nil {
			logW = f
		}
		if f, e := os.OpenFile(filepath.Join(execDir, "ngn_raw_uci.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666); e == nil {
			rawW = f
		}
	}
	logger := log.New(logW, "[NGN DEBUG] ", log.LstdFlags|log.Lmicroseconds)
	rawUCILogger := log.New(rawW, "", log.LstdFlags|log.Lmicroseconds)

	logger.Println("=== NGN Chess Engine Starting ===")
	logger.Printf("Executable path: %s", execPath)
	logger.Printf("Log file directory: %s", execDir)
	rawUCILogger.Println("=== RAW UCI MESSAGE LOG ===")
	rawUCILogger.Println("Format: >>> = sent to engine, <<< = sent from engine")

	return &UCIEngine{
		position:                newUCIStartingPosition(),
		searcher:                NewSearchEngine(),
		debugMode:               false,
		engineName:              "ngn",
		engineAuthor:            "Bryan Ehrlich",
		version:                 "0.1.0",
		timeManager:             newUCITimeManager(),
		movesPlayed:             0,
		lastScore:               0,
		debugLogger:             logger,
		rawUCILogger:            rawUCILogger,
		allowResignation:        false, // Default to no resignation
		now:                     time.Now,
		copyPosition:            func(pos *Position) *Position { return pos.Copy() },
		evaluatorConfig:         newUCIEvaluatorConfig(),
		startupDefaults:         uciEvaluatorDefaults{backend: uciEvaluatorHCE},
		researchEvaluatorLocked: true,
		ownBook:                 false,
		startupOwnBook:          false,
		advertiseTunables:       os.Getenv("NGN_TUNABLES") == "1",
		multiPV:                 1,
		syzygy:                  syzygyOptions{probeDepth: 1, rule50: true, probeLimit: 7},
	}
}

// sendUCIMessage sends a UCI message and logs it
func (uci *UCIEngine) sendUCIMessage(output io.Writer, message string) {
	if sessionOutput, ok := output.(*uciSessionWriter); ok {
		sessionOutput.sendMessage(uci, message)
		return
	}
	uci.rawUCILogger.Printf("<<< %s", message)
	fmt.Fprintln(output, message)
}

// SetResignationPolicy sets whether the engine should resign in hopeless positions
func (uci *UCIEngine) SetResignationPolicy(allowResignation bool) {
	uci.lifecycleMu.Lock()
	uci.allowResignation = allowResignation
	uci.lifecycleMu.Unlock()
}

// ConfigureStartupVersion sets the release identity before Run. Metadata is
// read under the same lifecycle lock, independently of search/evaluation state.
func (uci *UCIEngine) ConfigureStartupVersion(version string) error {
	if version == "" || strings.ContainsAny(version, "\r\n\x00") {
		return fmt.Errorf("invalid UCI version")
	}
	uci.lifecycleMu.Lock()
	uci.version = version
	uci.lifecycleMu.Unlock()
	return nil
}

// ConfigureStartupThreadScheduler lets the one-engine executable own its Go
// scheduler. Library engines retain no process-global scheduling side effects.
func (uci *UCIEngine) ConfigureStartupThreadScheduler(update func(int)) {
	uci.joinSearch(true)
	uci.lifecycleMu.Lock()
	uci.threadScheduler = update
	uci.lifecycleMu.Unlock()
	if update != nil {
		update(uci.searcher.ThreadCount())
	}
}

// ConfigureStartupOwnBook lets an explicit launcher retain the audited
// book-free configuration while ordinary startup keeps its historical default.
func (uci *UCIEngine) ConfigureStartupOwnBook(enabled bool) {
	uci.joinSearch(true)
	uci.lifecycleMu.Lock()
	uci.ownBook = enabled
	uci.startupOwnBook = enabled
	uci.lifecycleMu.Unlock()
}

func (uci *UCIEngine) nowTime() time.Time {
	if uci.now == nil {
		return time.Now()
	}
	return uci.now()
}

// Helper function to create starting position
func newUCIStartingPosition() *Position {
	pos := &Position{
		Board: StartingBoard(),
		Tag:   WhiteCanCastleKingSide | WhiteCanCastleQueenSide | BlackCanCastleKingSide | BlackCanCastleQueenSide, Side: White,
		EnPassant:     NoSquare,
		HalfMoveClock: 0,
		Positions:     make(map[uint64]int),
	}
	// Add initial position to repetition tracking
	pos.positionsMutex.Lock()
	pos.Positions[pos.Hash()] = 1
	pos.positionsMutex.Unlock()
	return pos
}

// Run starts the UCI engine main loop
// syncWriter serializes concurrent writes to the underlying writer. The search
// goroutine and the main Run loop both emit UCI lines (info / bestmove vs
// readyok / id ...); without serialization those writes race on the writer (a
// bytes.Buffer in tests, os.Stdout in production). One lock per whole message
// keeps lines from interleaving.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (uci *UCIEngine) Run(input io.Reader, output io.Writer) {
	defer GetGlobalCrashHandler().SafeRecover("UCIEngine.Run", map[string]interface{}{
		"engine_name": uci.engineName,
		"debug_mode":  uci.debugMode,
	})

	// Serialize every write so the search goroutine and this loop cannot corrupt
	// the output channel; hand the wrapped writer to all command handlers.
	out := &syncWriter{w: output}
	scanner := bufio.NewScanner(input)
	// A position command carries the whole game, about six bytes a ply.
	scanner.Buffer(make([]byte, 64<<10), 16<<20)

	for scanner.Scan() {
		command := strings.TrimSpace(scanner.Text())
		if command == "" {
			continue
		}

		// Log raw UCI input
		uci.rawUCILogger.Printf(">>> %s", command)

		if uci.debugMode {
			fmt.Fprintf(out, "info string received: %s\n", command)
		}

		// Wrap each command in panic recovery; handleCommand reports whether the
		// loop should terminate (the quit command).
		quit := false
		func() {
			defer GetGlobalCrashHandler().SafeRecover("UCIEngine.handleCommand", map[string]interface{}{
				"command": command,
				"time":    time.Now().Format(time.RFC3339),
			})
			quit = uci.handleCommand(command, out)
		}()
		if quit {
			break
		}
	}

	if err := scanner.Err(); err != nil {
		uci.sendUCIMessage(out, "info string error reading input: "+err.Error())
	}

	// The loop has ended (quit command or input EOF): stop and JOIN any in-flight
	// search so the search goroutine never outlives Run. This is what makes
	// process-level tests race-clean — no output write or shared-state mutation
	// happens after Run returns.
	uci.handleQuit(out)
}

// handleCommand processes UCI commands
func (uci *UCIEngine) handleCommand(command string, output io.Writer) (quit bool) {
	parts := strings.Fields(command)
	if len(parts) == 0 {
		return false
	}

	cmd := parts[0]
	args := parts[1:]

	switch cmd {
	case "uci":
		uci.handleUCI(output)
	case "debug":
		uci.handleDebug(args, output)
	case "isready":
		uci.handleIsReady(output)
	case "getoption":
		uci.joinSearch(false)
		if len(args) >= 2 && strings.EqualFold(args[0], "name") {
			name := strings.Join(args[1:], " ")
			if reportEmbeddedNetSHA256 && strings.EqualFold(name, "EvalFileSHA256") {
				uci.sendUCIMessage(output, "info string option current: EvalFileSHA256 = "+DefaultNetSHA256)
				return
			}
			for _, p := range TunableSearchParams {
				if strings.EqualFold(p.Name, name) {
					uci.sendUCIMessage(output, fmt.Sprintf("info string option current: %s = %d", p.Name, *p.Ptr))
					return
				}
			}
		}
		if len(args) >= 2 {
			if frozen, ok := frozenOption(strings.Join(args[1:], " ")); ok {
				uci.sendUCIMessage(output, frozenOptionError(frozen))
				return
			}
		}
		uci.sendUCIMessage(output, "info string error getoption requires a numeric search option name")
	case "setoption":
		uci.handleSetOption(keepOptionValue(command, args), output)
	case "register":
		uci.handleRegister(args, output)
	case "ucinewgame":
		uci.handleNewGame(output)
	case "position":
		uci.handlePosition(args, output)
	case "go":
		uci.handleGo(args, output)
	case "stop":
		uci.handleStop(output)
	case "ponderhit":
		uci.handlePonderHit(output)
	case "eval":
		uci.joinSearch(false)
		uci.handleEvalDiagnostic(output, len(args) == 1 && args[0] == "file")
	case "quit":
		uci.handleQuit(output)
		return true
	default:
		if uci.debugMode {
			fmt.Fprintf(output, "info string unknown command: %s\n", cmd)
		}
	}
	return false
}

// handleUCI responds to the uci command
func (uci *UCIEngine) handleUCI(output io.Writer) {
	uci.lifecycleMu.Lock()
	name, version, author := uci.engineName, uci.version, uci.engineAuthor
	evalFileDefault := uci.startupDefaults.file
	useNNUEDefault := uci.startupDefaults.useNNUE
	wideDefault := uci.startupDefaults.pp3wideThreats
	ownBookDefault := uci.startupOwnBook
	uci.lifecycleMu.Unlock()
	uci.sendUCIMessage(output, fmt.Sprintf("id name %s %s", name, version))
	uci.sendUCIMessage(output, fmt.Sprintf("id author %s", author))
	if evalFileDefault == "" {
		evalFileDefault = "<empty>"
	}

	// Engine options (we can add more later)
	uci.sendUCIMessage(output, "option name Hash type spin default 128 min 1 max 1024")
	uci.sendUCIMessage(output, "option name Threads type spin default 1 min 1 max 64")
	uci.sendUCIMessage(output, "option name MultiPV type spin default 1 min 1 max 64")
	uci.sendUCIMessage(output, "option name SyzygyPath type string default <empty>")
	uci.sendUCIMessage(output, "option name SyzygyProbeDepth type spin default 1 min 1 max 100")
	uci.sendUCIMessage(output, "option name Syzygy50MoveRule type check default true")
	uci.sendUCIMessage(output, "option name SyzygyProbeLimit type spin default 7 min 0 max 7")
	uci.sendUCIMessage(output, "option name Move Overhead type spin default 100 min 0 max 5000")
	uci.sendUCIMessage(output, fmt.Sprintf("option name W2ScoreTime type spin default %d min 0 max 1", acceptedOptionDefaults["W2ScoreTime"]))
	uci.sendUCIMessage(output, fmt.Sprintf("option name OwnBook type check default %t", ownBookDefault))
	uci.sendUCIMessage(output, fmt.Sprintf("option name EvalFile type string default %s", evalFileDefault))
	if !reportEmbeddedNetSHA256 {
		uci.sendUCIMessage(output, "option name EvalSpec type string default <empty>")
	}
	if sf17Available {
		uci.sendUCIMessage(output, "option name EvalScalePct type string default "+sf17DefaultScalePct)
		uci.sendUCIMessage(output, "option name EvalPost type combo default raw var raw var sf17")
	}
	uci.sendUCIMessage(output, fmt.Sprintf("option name UseNNUE type check default %t", useNNUEDefault))

	uci.sendUCIMessage(output, fmt.Sprintf("option name PP3WideThreats type check default %t", wideDefault))

	// Search tunables are always settable. Advertise them for diagnostics on request.
	if uci.advertiseTunables {
		for _, p := range TunableSearchParams {
			uci.sendUCIMessage(output, fmt.Sprintf("option name %s type spin default %d min %d max %d", p.Name, p.Def, p.Min, p.Max))
		}
	}
	if reportEmbeddedNetSHA256 && evalFileDefault == DefaultNetName {
		uci.sendUCIMessage(output, "info string option default: EvalFileSHA256 = "+DefaultNetSHA256)
	}

	uci.sendUCIMessage(output, "uciok")
}

// handleDebug handles debug mode toggle
func (uci *UCIEngine) handleDebug(args []string, output io.Writer) {
	if len(args) > 0 {
		switch args[0] {
		case "on":
			uci.debugMode = true
		case "off":
			uci.debugMode = false
		}
	}
}

// handleIsReady responds to isready command
func (uci *UCIEngine) handleIsReady(output io.Writer) {
	// Allocate the hash table here, not in the first go, where it costs clock
	// time. During a search it exists, and readyok must not wait.
	if !uci.isSearching() {
		uci.searcher.PrepareHash()
	}
	uci.sendUCIMessage(output, "readyok")
}

// handleSetOption handles option setting
func (uci *UCIEngine) handleSetOption(args []string, output io.Writer) {
	// Parse "name <name> value <value>" format
	var optionName, optionValue string
	for i := 0; i < len(args); i++ {
		if args[i] == "name" && i+1 < len(args) {
			// Collect name until "value" keyword
			nameStart := i + 1
			nameEnd := nameStart
			for j := nameStart; j < len(args); j++ {
				if args[j] == "value" {
					break
				}
				nameEnd = j + 1
			}
			optionName = strings.Join(args[nameStart:nameEnd], " ")
		}
		if args[i] == "value" && i+1 < len(args) {
			optionValue = strings.Join(args[i+1:], " ")
			break
		}
	}

	// Handle specific options
	switch strings.ToLower(optionName) {
	case "syzygypath":
		if optionValue == "<empty>" {
			optionValue = ""
		}
		tables := syzygy.Open(optionValue)
		uci.updateSyzygy(func(options *syzygyOptions) {
			options.tables.Close()
			options.tables = tables
		})
	case "syzygyprobedepth":
		value, err := strconv.Atoi(optionValue)
		if err == nil && value >= 1 && value <= 100 {
			uci.updateSyzygy(func(options *syzygyOptions) { options.probeDepth = value })
		}
	case "syzygy50moverule":
		switch strings.ToLower(optionValue) {
		case "true", "false":
			uci.updateSyzygy(func(options *syzygyOptions) { options.rule50 = strings.EqualFold(optionValue, "true") })
		}
	case "syzygyprobelimit":
		value, err := strconv.Atoi(optionValue)
		if err == nil && value >= 0 && value <= 7 {
			uci.updateSyzygy(func(options *syzygyOptions) { options.probeLimit = value })
		}
	case "w2scoretime":
		value, err := strconv.Atoi(optionValue)
		if err != nil || value < 0 || value > 1 {
			break
		}
		uci.joinSearch(false)
		uci.lifecycleMu.Lock()
		uci.timeManager.scoreTime.enabled = value == 1
		uci.lifecycleMu.Unlock()
	case "move overhead":
		milliseconds, err := strconv.Atoi(optionValue)
		if err != nil || milliseconds < minMoveOverheadMilliseconds || milliseconds > maxMoveOverheadMilliseconds {
			break
		}
		uci.joinSearch(false)
		uci.lifecycleMu.Lock()
		err = uci.timeManager.SetMoveOverhead(milliseconds)
		uci.lifecycleMu.Unlock()
		if err != nil {
			panic(err)
		}
	case "hash":
		mb, err := strconv.Atoi(optionValue)
		if err != nil {
			break
		}
		if clamped := min(max(mb, MinHashMB), MaxHashMB); clamped != mb {
			uci.sendUCIMessage(output, fmt.Sprintf("info string Hash %d is outside %d..%d MB; using %d", mb, MinHashMB, MaxHashMB, clamped))
			mb = clamped
		}
		uci.joinSearch(false)
		if err := uci.searcher.ResizeHash(mb); err != nil {
			panic(err)
		}
	case "threads":
		count, err := strconv.Atoi(optionValue)
		if err != nil || validateThreadCount(count) != nil {
			break
		}
		uci.joinSearch(false)
		if err := uci.searcher.ConfigureThreads(count); err != nil {
			panic(err)
		}
		uci.lifecycleMu.Lock()
		update := uci.threadScheduler
		uci.lifecycleMu.Unlock()
		if update != nil {
			update(count)
		}
		uci.sendUCIMessage(output, fmt.Sprintf("info string threads configured %d effective %d", count, count))
	case "multipv":
		count, err := strconv.Atoi(optionValue)
		if err != nil || count < 1 || count > 64 {
			break
		}
		uci.joinSearch(false)
		uci.lifecycleMu.Lock()
		uci.multiPV = count
		uci.lifecycleMu.Unlock()
	case "ownbook":
		normalized := strings.ToLower(strings.TrimSpace(optionValue))
		if normalized != "true" && normalized != "false" {
			return
		}
		uci.joinSearch(false)
		uci.lifecycleMu.Lock()
		uci.ownBook = normalized == "true"
		uci.lifecycleMu.Unlock()
	case "evalbackend":
		uci.joinSearch(false)
		if uci.researchEvaluatorIsLocked() {
			uci.sendEvalOptionError(output, "research startup evaluator is locked")
			return
		}
		uci.handleEvalBackendOption(optionValue, output)
		return
	case "evalfile":
		uci.joinSearch(false)
		uci.handleEvalFileOption(optionValue, output)
		return
	case "evalspec":
		uci.joinSearch(false)
		if !reportEmbeddedNetSHA256 {
			uci.handleEvalSpecOption(optionValue, output)
			return
		}
	case "evalscalepct", "evalpost":
		uci.joinSearch(false)
		if sf17Available {
			uci.handleSF17Option(strings.ToLower(optionName), optionValue, output)
			return
		}
	case "pp3widethreats":
		uci.joinSearch(false)
		uci.handlePP3WideThreatsOption(optionValue, output)
		return

	case "usennue":
		uci.joinSearch(false)
		uci.handleUseNNUEOption(optionValue, output)
		return
	default:
		if frozen, ok := frozenOption(optionName); ok {
			uci.sendUCIMessage(output, frozenOptionError(frozen))
			return
		}
		if isTunableParam(optionName) {
			uci.joinSearch(false)
			oldQChecks := W2QChecks
			oldProbCut, oldFailSoft := ProbCutV2, FailSoft
			oldNNUERule50, oldCorrBoundGuard := NNUERule50, CorrBoundGuard
			oldEvalStackRaw, oldTTRule50Guard, oldQPVTTCut, oldQNoStalemate := EvalStackRaw, TTRule50Guard, QPVTTCut, QNoStalemate
			oldMaterialScale, oldMaterialBase, oldMaterialDivisor := W2MaterialScale, W2MaterialBase, W2MaterialDivisor
			oldSelectivity := searchSelectivitySettings()
			oldNGP2Post := ngp2EvalPostSettings()
			oldHistory, oldPrune, oldDepth := v2BundleHistory, v2BundlePrune, v2BundleDepth
			setTunableParam(optionName, optionValue)
			if v2BundleHistory != oldHistory || v2BundlePrune != oldPrune || v2BundleDepth != oldDepth ||
				W2MaterialScale != oldMaterialScale || W2MaterialBase != oldMaterialBase || W2MaterialDivisor != oldMaterialDivisor ||
				NNUERule50 != oldNNUERule50 || CorrBoundGuard != oldCorrBoundGuard ||
				(oldNGP2Post != ngp2EvalPostSettings() && uci.evaluatorConfigSnapshot().backendName() == EvaluatorBackendNGP2Name) {
				// Bounds and correction histories depend on the evaluation and learning policies.
				uci.searcher.NewGame()
			} else if W2QChecks != oldQChecks || ProbCutV2 != oldProbCut || FailSoft != oldFailSoft || searchSelectivitySettings() != oldSelectivity ||
				EvalStackRaw != oldEvalStackRaw || TTRule50Guard != oldTTRule50Guard || QPVTTCut != oldQPVTTCut || QNoStalemate != oldQNoStalemate {
				// These options change the bounds that can be stored in the TT.
				// Discard bounds and ordering hints from the previous search policy.
				uci.searcher.ClearHash()
			}
		}
	}

	if uci.debugMode {
		fmt.Fprintf(output, "info string option set: %s = %s\n", optionName, optionValue)
	}
}

func (uci *UCIEngine) updateSyzygy(update func(*syzygyOptions)) {
	uci.joinSearch(false)
	uci.lifecycleMu.Lock()
	update(&uci.syzygy)
	uci.lifecycleMu.Unlock()
	uci.searcher.ClearHash()
}

func searchSelectivitySettings() [13]int {
	return [13]int{
		nmpAllNodes, nmpSurplus, nmpSurplusDivisor, nmpSurplusCap, nmpVerifyDepth,
		iirV2, iirV2TTDepthOffset, multiCut, multiCutCutReduction, multiCutTTReduction,
		razor, razorMargin, razorMaxDepth,
	}
}

// frozenOption reports whether name is an option this build compiled to a constant.
func frozenOption(name string) (string, bool) {
	for _, frozen := range v2FrozenOptions {
		if strings.EqualFold(frozen, name) {
			return frozen, true
		}
	}
	return "", false
}

func frozenOptionError(name string) string {
	return "info string error: " + name + " is fixed in this build; rebuild with the ngn_tune tag"
}

func isTunableParam(name string) bool {
	for i := range TunableSearchParams {
		if strings.EqualFold(TunableSearchParams[i].Name, name) {
			return true
		}
	}
	return false
}

// setTunableParam applies a search-parameter override registered in
// TunableSearchParams (matched case-insensitively), clamping to [Min,Max].
// Returns false if the name is not a known tunable.
func setTunableParam(name, value string) bool {
	lname := strings.ToLower(name)
	for i := range TunableSearchParams {
		p := &TunableSearchParams[i]
		if strings.ToLower(p.Name) == lname {
			v, err := strconv.Atoi(value)
			if err != nil {
				return true
			}
			if v < p.Min {
				v = p.Min
			}
			if v > p.Max {
				v = p.Max
			}
			*p.Ptr = v
			if p.Ptr == &tuneLMRBase || p.Ptr == &tuneLMRDivisor {
				rebuildLMRTable()
			}
			return true
		}
	}
	return false
}

// handleRegister handles registration (not needed for open source engine)
func (uci *UCIEngine) handleRegister(args []string, output io.Writer) {
	// Open source engine, no registration needed
}

// handleNewGame handles ucinewgame command
func (uci *UCIEngine) handleNewGame(output io.Writer) {
	uci.joinSearch(false)
	uci.position = newUCIStartingPosition()
	// Clear game-scoped TT and histories. Same-model HCE full and pawn caches stay warm.
	uci.searcher.NewGame()
	// The hash table is on the Go heap, so the next collection is not due until
	// the heap doubles: without this, each game's garbage adds up to that point.
	runtime.GC()

	// Reset game state
	uci.movesPlayed = 0
	uci.lastScore = 0
	moveOverhead := uci.timeManager.moveOverhead
	scoreTimeEnabled := uci.timeManager.scoreTime.enabled
	uci.timeManager = newUCITimeManager()
	uci.timeManager.moveOverhead = moveOverhead
	uci.timeManager.scoreTime.enabled = scoreTimeEnabled

	if uci.debugMode {
		fmt.Fprintf(output, "info string new game started\n")
	}
}

// handlePosition handles position setup
func (uci *UCIEngine) handlePosition(args []string, output io.Writer) {
	uci.joinSearch(false)
	if len(args) == 0 {
		uci.positionError(output, "expected startpos or fen")
		return
	}

	switch args[0] {
	case "startpos":
		uci.position = newUCIStartingPosition()
		args = args[1:] // Remove "startpos"
	case "fen":
		end := slices.Index(args, "moves")
		if end < 0 {
			end = len(args)
		}
		fields := slices.Clone(args[1:end])
		if len(fields) < 4 {
			uci.positionError(output, "a FEN needs at least four fields")
			return
		}
		// The halfmove clock and the move number may be left out.
		if len(fields) == 4 {
			fields = append(fields, "0")
		}
		if len(fields) == 5 {
			fields = append(fields, "1")
		}
		fields[4], fields[5] = moveCounter(fields[4], "0", 100), moveCounter(fields[5], "1", 1<<30)
		pos, err := playableFEN(fields[:6])
		if err != nil {
			uci.positionError(output, "%v", err)
			return
		}
		uci.position = pos
		args = args[end:] // Keep "moves" and what follows
	default:
		uci.positionError(output, "expected startpos or fen, got %q", args[0])
		return
	}

	// Without moves there is no last move; the one from the position before says nothing about this one.
	// The count of moves played stays: a GUI that sends every position without moves gives the clock no other
	// sign of how far the game is.
	uci.searcher.SetLastMovePlayed(EmptyMove)

	// Handle moves if present
	if len(args) >= 2 && args[0] == "moves" {
		moves := args[1:]
		uci.movesPlayed = 0
		for _, moveStr := range moves {
			move, err := ParseAlgebraicMove(moveStr, uci.position)
			if err != nil {
				// The position stays after the legal moves before this one.
				uci.positionError(output, "illegal move %s after %d moves (%v)", moveStr, uci.movesPlayed, err)
				return
			}

			// Make the move using GameMakeMove to track repetition history
			_, _, _, _ = uci.position.GameMakeMove(move)
			uci.movesPlayed++
			// Track the last move played for counter move heuristic
			uci.searcher.SetLastMovePlayed(move)
		}
	}
}

// SearchParams holds parameters for the search
type SearchParams struct {
	Depth       int
	Nodes       uint64
	MoveTime    int // milliseconds
	WhiteTime   int // milliseconds
	BlackTime   int // milliseconds
	WhiteInc    int // milliseconds increment
	BlackInc    int // milliseconds increment
	MovesToGo   int
	Infinite    bool
	Ponder      bool
	SearchMoves []string // nil when searchmoves was omitted
	// HasClock and HasMoveTime record that the limit was given: a clock that has
	// reached zero is still a limit.
	HasClock    bool
	HasMoveTime bool
}

func (p SearchParams) clocked() bool { return p.HasClock || p.HasMoveTime }

// limitByNodesOrNothing marks the searches that only "stop" or a node budget end.
func (p *SearchParams) limitByNodesOrNothing() {
	// Fixed-node searches retain the one-thread policy: without another limit,
	// only the explicit node budget ends the search.
	if p.Nodes > 0 && p.Depth == 0 && !p.clocked() {
		p.Infinite = true
	}
	// A bare "go" (no limit at all) searches until "stop", as UCI expects; it used to answer at once with no search.
	// "depth 0" and "nodes 0" are no limit; "movetime 0" and "wtime 0" are a limit of nothing.
	if p.Nodes == 0 && p.Depth == 0 && !p.clocked() {
		p.Infinite = true
	}
}

// ignoreSpentClock drops the clock when the side to move's is zero and the go
// also has a depth or node limit: the zero counts as not sent.
func (p *SearchParams) ignoreSpentClock(whiteToMove bool) {
	mine := p.BlackTime
	if whiteToMove {
		mine = p.WhiteTime
	}
	if mine == 0 && p.HasClock && (p.Depth > 0 || p.Nodes > 0) {
		p.HasClock, p.WhiteTime, p.BlackTime = false, 0, 0
		p.limitByNodesOrNothing()
	}
}

// maxClockMilliseconds keeps a clock inside the range of time.Duration.
const maxClockMilliseconds = 1 << 40

// parseClock reads a time or increment in milliseconds. A negative value is
// zero and one too large to store is the maximum.
func parseClock(s string, value *int) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err == nil || errors.Is(err, strconv.ErrRange) {
		*value = int(min(max(n, 0), maxClockMilliseconds))
	}
}

func parseSearchParams(args []string) SearchParams {
	params, _ := parseUCIGo(args)
	return params
}

// The explicit infinite token controls result publication independently of
// the clock mode, which is also infinite for fixed-node and unqualified go.
func parseUCIGo(args []string) (SearchParams, bool) {
	params := SearchParams{}
	explicitInfinite := false
	mateDepth := 0
	readingSearchMoves := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "depth":
			if i+1 < len(args) {
				if value, err := strconv.Atoi(args[i+1]); err == nil {
					params.Depth = value
				}
				i++
			}
		case "nodes":
			if i+1 < len(args) {
				if value, err := strconv.ParseUint(args[i+1], 10, 64); err == nil {
					params.Nodes = value
				}
				i++
			}
		case "movetime":
			if i+1 < len(args) {
				parseClock(args[i+1], &params.MoveTime)
				params.HasMoveTime = true
				i++
			}
		case "wtime":
			if i+1 < len(args) {
				parseClock(args[i+1], &params.WhiteTime)
				params.HasClock = true
				i++
			}
		case "btime":
			if i+1 < len(args) {
				parseClock(args[i+1], &params.BlackTime)
				params.HasClock = true
				i++
			}
		case "winc":
			if i+1 < len(args) {
				parseClock(args[i+1], &params.WhiteInc)
				i++
			}
		case "binc":
			if i+1 < len(args) {
				parseClock(args[i+1], &params.BlackInc)
				i++
			}
		case "movestogo":
			if i+1 < len(args) {
				if value, err := strconv.Atoi(args[i+1]); err == nil {
					params.MovesToGo = value
				}
				i++
			}
		case "infinite":
			params.Infinite = true
			explicitInfinite = true
		case "ponder":
			params.Ponder = true
		case "searchmoves":
			if params.SearchMoves == nil {
				params.SearchMoves = []string{}
			}
			readingSearchMoves = true
			continue
		case "mate":
			// "mate N" (find a mate in N moves) runs as a 2N-ply depth limit unless a depth is also given.
			if i+1 < len(args) {
				if value, err := strconv.Atoi(args[i+1]); err == nil && value > 0 {
					mateDepth = 2 * value
				}
				i++
			}
		default:
			if readingSearchMoves {
				params.SearchMoves = append(params.SearchMoves, args[i])
			}
			continue
		}
		readingSearchMoves = false
	}
	if params.Depth == 0 && mateDepth > 0 {
		params.Depth = mateDepth
	}

	// A GUI may fill unused fields with zero, so a zero clock or movetime is a
	// limit only when there is no other one.
	if params.Depth > 0 || params.Nodes > 0 || explicitInfinite || params.MoveTime > 0 {
		if params.WhiteTime == 0 && params.BlackTime == 0 {
			params.HasClock = false
		}
	}
	if params.Depth > 0 || params.Nodes > 0 || explicitInfinite || params.WhiteTime > 0 || params.BlackTime > 0 {
		if params.MoveTime == 0 {
			params.HasMoveTime = false
		}
	}

	params.limitByNodesOrNothing()
	return params, explicitInfinite
}

func (uci *UCIEngine) beginSearchSession(receivedAt time.Time, params SearchParams, explicitInfinite bool) (*uciSearchSession, bool) {
	uci.lifecycleMu.Lock()
	defer uci.lifecycleMu.Unlock()
	if uci.activeSearch != nil {
		return nil, false
	}

	// Clear and configure receiver control before publication. A stop may arrive
	// at any point after activeSearch becomes visible and must remain observable.
	uci.searcher.ClearStop()
	uci.searcher.SetMaxNodes(params.Nodes)
	tm := *uci.timeManager
	tm.now = uci.now
	uci.nextSearchID++
	session := &uciSearchSession{
		id:                uci.nextSearchID,
		done:              make(chan struct{}),
		cancelled:         make(chan struct{}),
		holdBestMove:      explicitInfinite || params.Ponder,
		receivedAt:        receivedAt,
		params:            params,
		rootSource:        uci.position,
		timeManager:       &tm,
		movesPlayed:       uci.movesPlayed,
		lastScore:         uci.lastScore,
		debugMode:         uci.debugMode,
		allowResignation:  uci.allowResignation,
		copyPosition:      uci.copyPosition,
		ownBook:           uci.ownBook,
		configuredThreads: uci.searcher.ThreadCount(),
		searchV2:          SearchV2 != 0,
	}
	if session.searchV2 {
		session.rootSearch.multiPV = uci.multiPV
		session.rootSearch.syzygy = uci.syzygy
	}
	if params.Ponder && !explicitInfinite {
		session.ponderHit = make(chan struct{})
	}
	uci.activeSearch = session
	uci.searchState = uciSearchPrepared
	return session, true
}

func (uci *UCIEngine) markSearchRunning(session *uciSearchSession) bool {
	uci.lifecycleMu.Lock()
	defer uci.lifecycleMu.Unlock()
	if uci.activeSearch != session || uci.searchState != uciSearchPrepared || session.isCancelled() {
		return false
	}
	uci.searchState = uciSearchRunning
	return true
}

func (uci *UCIEngine) finishSearchSession(session *uciSearchSession) {
	session.completeOnce.Do(func() {
		uci.lifecycleMu.Lock()
		if uci.activeSearch == session {
			uci.activeSearch = nil
			uci.searchState = uciSearchIdle
		}
		close(session.done)
		uci.lifecycleMu.Unlock()
	})
}

func (uci *UCIEngine) isSearching() bool {
	uci.lifecycleMu.Lock()
	defer uci.lifecycleMu.Unlock()
	return uci.activeSearch != nil
}

// handleGo admits a search. The receipt clock is sampled before logging,
// parsing, allocation, position cloning, or any other setup work.
func (uci *UCIEngine) handleGo(args []string, output io.Writer) {
	receivedAt := uci.nowTime()
	uci.debugLogger.Printf("handleGo called with args: %v", args)
	params, explicitInfinite := parseUCIGo(args)
	// Every go gets one bestmove: the session before this one may still be retiring after its bestmove, or still be searching.
	uci.joinSearch(false)
	params.ignoreSpentClock(uci.position.Turn() == White)
	session, accepted := uci.beginSearchSession(receivedAt, params, explicitInfinite)
	if !accepted {
		uci.debugLogger.Println("Already searching, returning")
		if uci.debugMode {
			fmt.Fprintln(output, "info string already searching, returning")
		}
		return
	}
	// The session is already published in prepared state. The coordinator owns
	// all remaining setup and observes cancellation before entering search.
	go uci.runSearchSession(session, output)
	uci.debugLogger.Printf("Search coordinator launched for session %d", session.id)
}

// emitThreadReceipt publishes one per-go admission width after setup selects it. Completion is registered first and therefore runs last.
func (uci *UCIEngine) emitThreadReceipt(session *uciSearchSession, output io.Writer, effective int) {
	if session.configuredThreads <= 1 {
		return
	}
	session.threadReceiptOnce.Do(func() {
		uci.sendUCIMessage(output, fmt.Sprintf("info string threads configured %d effective %d", session.configuredThreads, effective))
	})
}

func (uci *UCIEngine) runSearchSession(session *uciSearchSession, output io.Writer) {
	defer uci.finishSearchSession(session)
	sessionOutput := &uciSessionWriter{session: session, w: output}
	session.rootSearch.startV2EvalCheck(sessionOutput)
	defer func() {
		if recovered := recover(); recovered != nil {
			originalStack := string(debug.Stack())
			if helperPanic, ok := recovered.(*searchWorkerPanic); ok {
				originalStack = string(helperPanic.stack)
			}
			uci.debugLogger.Printf("search session %d failed: %v", session.id, recovered)
			// Publish the active session's explicit error and legal fallback first.
			// Re-panic only inside the existing crash reporter afterward so its
			// recovery cannot bypass protocol completion.
			uci.publishSearchFailure(session, output, recovered)
			func() {
				defer GetGlobalCrashHandler().SafeRecover("UCIEngine.searchSession", map[string]interface{}{
					"session_id":     session.id,
					"params":         session.params,
					"moves_played":   session.movesPlayed,
					"original_stack": originalStack,
				})
				panic(recovered)
			}()
		}
	}()

	if !uci.prepareSearchSession(session, sessionOutput) {
		uci.emitThreadReceipt(session, sessionOutput, 1)
		uci.publishSearchResult(session, output, session.fallback, 0, nil)
		return
	}
	if !uci.markSearchRunning(session) {
		uci.emitThreadReceipt(session, sessionOutput, 1)
		uci.publishSearchResult(session, output, session.fallback, 0, nil)
		return
	}
	uci.searchSession(session, sessionOutput, output)
}

// prepareSearchSession holds an HCE/PST read lease while board fallback
// generation and copying use the process tables. It releases that lease before
// searchIterativeDeepeningPrepared takes the established sessionMu -> HCE lease
// order; the prepared search recomputes the copied root accumulator under the
// generation it admits.
func (uci *UCIEngine) prepareSearchSession(session *uciSearchSession, output io.Writer) bool {
	mustAcquireHCEModelUse()
	defer releaseHCEModelUse()

	// Establish a legal fallback before cloning or evaluator/search setup. The
	// command loop cannot mutate rootSource until it has cancelled and joined us.
	session.legalMoves = GenerateLegalMoves(session.rootSource)
	if session.searchV2 && session.params.SearchMoves != nil {
		var allowed []Move
		for _, move := range session.legalMoves {
			if slices.Contains(session.params.SearchMoves, move.ToString()) {
				allowed = append(allowed, move)
			}
		}
		if len(allowed) > 0 {
			session.rootSearch.moves = allowed
			session.legalMoves = allowed
		} else {
			uci.sendUCIMessage(output, "info string searchmoves contains no legal moves; searching all moves")
		}
	}
	if len(session.legalMoves) > 0 {
		session.fallback = session.legalMoves[0]
	}
	if session.debugMode {
		fmt.Fprintln(output, "info string handleGo called")
	}
	uci.debugLogger.Println("About to set up time management")
	if session.debugMode {
		fmt.Fprintln(output, "info string setting up time management")
	}
	session.timeManager.SetTimeControlAt(session.params, session.rootSource.Turn() == White, session.receivedAt)
	uci.debugLogger.Println("Time management set, about to update game state")
	if session.debugMode {
		fmt.Fprintln(output, "info string updating game state")
	}
	session.timeManager.UpdateGameState(session.movesPlayed, session.lastScore, session.lastScore, session.rootSource)
	if tmMovesLeftMode == incrementAwareMovesLeft && session.timeManager.timeControl == Tournament && session.params.MovesToGo <= 0 {
		session.timeManager.computeTournamentLimits()
	}
	uci.debugLogger.Println("About to start search goroutine")
	if session.debugMode {
		fmt.Fprintln(output, "info string starting search goroutine")
	}
	// A spent clock does not excuse an unsearched move: with a choice to make,
	// the search still runs, to depth 1.
	if session.isCancelled() {
		return false
	}
	session.expired = session.timeManager.SetupDeadlineExceeded()
	if session.expired && len(session.legalMoves) < 2 {
		return false
	}

	copyPosition := session.copyPosition
	if copyPosition == nil {
		copyPosition = func(pos *Position) *Position { return pos.Copy() }
	}
	session.root = copyPosition(session.rootSource)
	if session.root == nil {
		panic("position copy returned nil")
	}
	if session.isCancelled() {
		return false
	}
	session.expired = session.expired || session.timeManager.SetupDeadlineExceeded()
	return !session.expired || len(session.legalMoves) >= 2
}

// rescueDepthOne returns the manager for the search that replaces one the clock
// left no room for. It only ends at depth 1 or on stop.
func (uci *UCIEngine) rescueDepthOne(session *uciSearchSession) *TimeManager {
	tm := newTimeManager(session.timeManager.now)
	tm.SetTimeControlAt(SearchParams{Depth: 1}, true, session.receivedAt)
	uci.searcher.SetMaxNodes(0)
	return tm
}

// searchSession performs the actual search on session-private state.
func (uci *UCIEngine) searchSession(session *uciSearchSession, output io.Writer, rawOutput io.Writer) {
	params := session.params
	uci.debugLogger.Printf("search() function started with params: %+v", params)
	if session.debugMode {
		fmt.Fprintf(output, "info string search() function started\n")
	}

	uci.debugLogger.Println("search initialized, setting flags")
	if session.debugMode {
		fmt.Fprintf(output, "info string search initialized\n")
	}

	// Determine maximum search depth
	maxDepth := params.Depth
	if maxDepth <= 0 {
		// No explicit depth specified - use time-based search with high max depth
		maxDepth = MaximumDepth
	}

	// Initialize search variables
	var bestMove Move
	var bestScore int
	var diag *s2Diag
	lastIterationScore := session.lastScore

	if session.debugMode {
		fmt.Fprintf(output, "info string time control: %s, allocated: %dms\n",
			session.timeManager.GetTimeControlString(),
			session.timeManager.GetAllocatedTime().Milliseconds())
	}

	// Debug: Always output what we're doing
	if session.debugMode {
		fmt.Fprintf(output, "info string starting search, maxDepth=%d\n", maxDepth)
	}

	// The NGN-authored embedded book is opt-in for this search session.
	bookMove, bookFound := EmptyMove, false
	tb := session.rootSearch.syzygy
	if session.ownBook && session.rootSearch.multiPV <= 1 && !(session.searchV2 && params.SearchMoves != nil) &&
		!(tb.active() && tb.eligible(session.root, tb.probeDepth)) {
		bookMove, bookFound = ProbeEmbeddedBook(session.root)
	}

	if bookFound {
		uci.emitThreadReceipt(session, output, 1)
		uci.debugLogger.Printf("Opening book hit! Move: %v", bookMove.ToString())
		if session.debugMode {
			fmt.Fprintf(output, "info string opening book move: %s\n", bookMove.ToString())
		}

		bestMove = bookMove
		bestScore = 50
		uci.debugLogger.Printf("Using book move: %v with score %d", bestMove.ToString(), bestScore)

		// Output the book move result
		fmt.Fprintf(output, "info depth 1 score cp %d nodes 1 time 0 nps 0 pv %s\n",
			bestScore, bestMove.ToString())
	} else {
		uci.debugLogger.Printf("No opening book move found for current position")
		if session.debugMode {
			fmt.Fprintf(output, "info string no book move found, starting search\n")
		}

		// Perform iterative deepening search with callback for UCI info output
		uci.debugLogger.Printf("Starting SearchIterativeDeepeningWithCallback, maxDepth=%d", maxDepth)

		// Define callback to send UCI info after each depth completes
		depthCallback := func(searchInfo *SearchInfo) {
			depth := searchInfo.Depth
			score := searchInfo.BestScore
			move := searchInfo.BestMove
			nodes := searchInfo.Nodes

			// Suppress progress from an iteration that raced an explicit stop.
			if session.isCancelled() {
				uci.debugLogger.Printf("STOP COMMAND received during search")
				return
			}

			// Update best move and score
			bestMove = move
			bestScore = score
			lastIterationScore = score

			// Update time manager with score change
			session.timeManager.UpdateGameState(session.movesPlayed, lastIterationScore, score, session.root)

			// Send search info
			elapsed := session.timeManager.GetElapsedTime()

			// Calculate NPS
			var nps int
			if elapsed.Seconds() > 0 {
				nps = int(float64(nodes) / elapsed.Seconds())
			}

			// seldepth tracks the max ply reached including quiescence; floor at depth.
			seldepth := max(searchInfo.SelDepth, depth)
			sendLine := func(rank int, score int, move Move, pv []Move) {
				multipv := ""
				if session.searchV2 {
					multipv = fmt.Sprintf("multipv %d ", rank)
				}
				pvStr := move.ToString()
				if len(pv) > 0 {
					pvStr = pv[0].ToString()
					for _, tail := range pv[1:] {
						pvStr += " " + tail.ToString()
					}
				}
				scoreStr := uciScore(score)
				tbHits := ""
				if tb.active() {
					tbHits = fmt.Sprintf(" tbhits %d", searchInfo.TBHits)
				}
				infoMsg := fmt.Sprintf("info depth %d seldepth %d %sscore %s nodes %d time %d nps %d hashfull %d%s pv %s",
					depth, seldepth, multipv, scoreStr, nodes, elapsed.Milliseconds(), nps, searchInfo.Hashfull, tbHits, pvStr)
				uci.sendUCIMessage(output, infoMsg)
				uci.debugLogger.Printf("Sent info line for depth %d: score=%s bestMove=%s", depth, scoreStr, move.ToString())
			}

			// Search copied reporting state before entering this non-reentrant callback.
			if len(searchInfo.rootLines) == 0 {
				sendLine(1, score, move, searchInfo.PV[:min(searchInfo.PVLength, 32)])
			} else {
				for i, line := range searchInfo.rootLines {
					sendLine(i+1, line.score, line.move, line.pv)
				}
			}
		}

		// Run the search - this handles progressive TT building and aspiration windows internally
		search := func(depth int, tm *TimeManager) *SearchInfo {
			return uci.searcher.searchIterativeDeepeningPreparedWithRoot(session.root, depth, tm, depthCallback, func(effective int) {
				uci.emitThreadReceipt(session, output, effective)
			}, session.rootSearch)
		}
		var info *SearchInfo
		if session.expired {
			info = search(1, uci.rescueDepthOne(session))
		} else {
			info = search(maxDepth, session.timeManager)
			clock := session.timeManager.timeControl
			if info.BestMove == EmptyMove && (clock == Tournament || clock == TimePerMove) &&
				len(session.legalMoves) >= 2 && !session.isCancelled() {
				info = search(1, uci.rescueDepthOne(session))
			}
		}

		diag = &info.s2diag
		uci.debugLogger.Printf("SearchIterativeDeepeningWithCallback completed: depth=%d, bestMove=%v, bestScore=%d, nodes=%d",
			info.Depth, info.BestMove, info.BestScore, info.Nodes)
		// A node limit can interrupt a depth before its progress callback.
		if params.Nodes > 0 {
			session.rootSearch.reportV2EvalCheck(output)
			if tb.active() {
				uci.sendUCIMessage(output, fmt.Sprintf("info nodes %d tbhits %d", info.Nodes, info.TBHits))
			} else {
				uci.sendUCIMessage(output, fmt.Sprintf("info nodes %d", info.Nodes))
			}
		}

		// RT1: end-of-search counter dump (behind `debug on`). Surfaces the search
		// statistics already tracked in SearchInfo so pruning behaviour is visible in
		// real searches — e.g. watch nmcut to confirm null-move pruning actually fires.
		if session.debugMode {
			uci.sendUCIMessage(output, fmt.Sprintf(
				"info string stats depth %d seldepth %d nodes %d qnodes %d nmcut %d lmr %d lmp %d fut %d seeq %d ttcut %d tthits %d betacut %d checkext %d singext %d",
				info.Depth, info.SelDepth, info.Nodes, info.QNodes,
				info.NullMoveCutoffs, info.LMRReductions, info.LMPPrunes, info.FutilityPrunes, info.SEEQuietPrunes,
				info.TTCutoffs, info.TTHits, info.BetaCutoffs, info.CheckExtensions, info.SingularExtensions))
			// EBF-attribution dump (docs/11 §3). The `stats` line above is a frozen
			// contract (nodecheck.sh seds it); these sd_* lines are additive and never
			// contain a bare token named "nodes".
			uci.sendUCIMessage(output, fmt.Sprintf(
				"info string sd_order mln %d ttlist %d bcut %d fmc %d cidx %d/%d/%d/%d/%d ctried %d cuttt %d cutcap %d cutpromo %d cutkill %d cutcntr %d cuthist %d",
				info.MoveLoopNodes, info.TTMoveListed, info.BetaCutoffs, info.FirstMoveCutoffs,
				info.CutIdxHist[0], info.CutIdxHist[1], info.CutIdxHist[2], info.CutIdxHist[3], info.CutIdxHist[4],
				info.CutTriedSum, info.CutByTT, info.CutByCapture, info.CutByPromo, info.CutByKiller, info.CutByCounter, info.CutByQuietHist))
			// Class of the cutting move among NON-first cutoffs (ordering misses),
			// split move2/move3/move4+ — says which class deserved to be ordered first.
			uci.sendUCIMessage(output, fmt.Sprintf(
				"info string sd_miss m2/m3/m4+ tt %d/%d/%d cap %d/%d/%d promo %d/%d/%d kill %d/%d/%d cntr %d/%d/%d qh %d/%d/%d",
				info.CutMissByClass[0][0], info.CutMissByClass[0][1], info.CutMissByClass[0][2],
				info.CutMissByClass[1][0], info.CutMissByClass[1][1], info.CutMissByClass[1][2],
				info.CutMissByClass[2][0], info.CutMissByClass[2][1], info.CutMissByClass[2][2],
				info.CutMissByClass[3][0], info.CutMissByClass[3][1], info.CutMissByClass[3][2],
				info.CutMissByClass[4][0], info.CutMissByClass[4][1], info.CutMissByClass[4][2],
				info.CutMissByClass[5][0], info.CutMissByClass[5][1], info.CutMissByClass[5][2]))
			uci.sendUCIMessage(output, fmt.Sprintf(
				"info string sd_band fmc/bcut d12 %d/%d d35 %d/%d d69 %d/%d d10 %d/%d",
				info.FmcBand[0], info.BcutBand[0], info.FmcBand[1], info.BcutBand[1],
				info.FmcBand[2], info.BcutBand[2], info.FmcBand[3], info.BcutBand[3]))
			uci.sendUCIMessage(output, fmt.Sprintf(
				"info string sd_prune rfp %d nmtry %d nmcut %d pcut %d fut %d lmp %d seecap %d seeq %d histp %d alln %d alltried %d pvn %d",
				info.RFPPrunes, info.NullMoveTries, info.NullMoveCutoffs, info.ProbcutPrunes,
				info.FutilityPrunes, info.LMPPrunes, info.SEECapPrunes, info.SEEQuietPrunes, info.HistPrunes,
				info.AllNodes, info.AllTriedSum, info.PVNodesExact))
			uci.sendUCIMessage(output, fmt.Sprintf(
				"info string sd_lmr scout %d red %d redplies %d lmrre %d pvre %d",
				info.NullWindowScouts, info.LMRReductions, info.LMRPliesSum, info.LMRReSearches, info.PVReSearches))
			uci.sendUCIMessage(output, fmt.Sprintf(
				"info string sd_q qn %d qcap %d qttp %d qtthit %d qttcut %d qstand %d qdelta %d qsee %d qbcut %d qstore %d",
				info.QNodes, info.QDepthCapHits, info.QTTProbes, info.QTTHits, info.QTTCutoffs,
				info.QStandPatCuts, info.QDeltaPrunes, info.QSEEPrunes, info.QBetaCutoffs, info.QSearchTTStores))
			uci.sendUCIMessage(output, fmt.Sprintf(
				"info string sd_root aspfl %d aspfh %d aspab %d bmchg %d iid %d singtry %d singok %d extclamp %d chk %d recap %d pp %d",
				info.AspFailLows, info.AspFailHighs, info.AspAbandoned, info.RootBestMoveChanges,
				info.IIDSearches, info.SingularTries, info.SingularExtensions, info.ExtBudgetClamps,
				info.CheckExtensions, info.RecaptureExtensions, info.PassedPawnExtensions))
			uci.sendUCIMessage(output, fmt.Sprintf("info string sd_count old %d new %d entered %d",
				info.LegacyNodes, info.LegalChildren, info.ChildPositionsEntered))
			uci.sendUCIMessage(output, fmt.Sprintf("info string sd_ext counted %d applied %d check %d passed %d singular %d clamped %d",
				info.ExtensionPlies, info.AppliedExtensionPlies, info.CheckExtensions, info.PassedPawnExtensions, info.SingularExtensions, info.ExtBudgetClamps))
			uci.sendUCIMessage(output, fmt.Sprintf("info string sd_selectivity iir %d", info.IIRReductions))
			corr := info.CorrectionUpdates
			uci.sendUCIMessage(output, fmt.Sprintf("info string sd_corr exact_down %d exact_up %d lower_down %d lower_up %d upper_down %d upper_up %d suppressed %d",
				corr[Exact][0], corr[Exact][1], corr[LowerBound][0], corr[LowerBound][1], corr[UpperBound][0], corr[UpperBound][1], info.CorrectionSuppressed))
			uci.sendUCIMessage(output, fmt.Sprintf("info string sd_improving differences %d", info.ImprovingDifferences))
			uci.sendUCIMessage(output, fmt.Sprintf("info string sd_qstale probes %d stalemates %d", info.QStalemateProbes, info.QStalemates))
		}

		// Use final result from search
		if info.BestMove != EmptyMove {
			bestMove = info.BestMove
			bestScore = info.BestScore
		}

		uci.debugLogger.Printf("=== SEARCH COMPLETE ===")
	}

	uci.publishSearchResult(session, rawOutput, bestMove, bestScore, diag)
	uci.debugLogger.Printf("=== EXITING search() FUNCTION ===")
}

func uciScore(score int) string {
	switch {
	case score == INFINITY || score == -INFINITY:
		return "cp 0"
	case score >= MATE_IN_MAX:
		return fmt.Sprintf("mate %d", (MATE_VALUE-score+1)/2)
	case score <= -MATE_IN_MAX:
		return fmt.Sprintf("mate %d", -((MATE_VALUE + score + 1) / 2))
	default:
		return fmt.Sprintf("cp %d", score)
	}
}

func (uci *UCIEngine) publishSearchFailure(session *uciSearchSession, output io.Writer, recovered any) {
	session.waitForBestMove()
	session.resultOnce.Do(func() {
		session.outputMu.Lock()
		defer session.outputMu.Unlock()
		if session.suppress.Load() {
			return
		}
		uci.sendUCIMessage(output, fmt.Sprintf("info string error search session failed: %v", recovered))
		uci.commitAndSendBestMoveLocked(session, output, session.fallback, 0)
	})
}

func (uci *UCIEngine) publishSearchResult(session *uciSearchSession, output io.Writer, bestMove Move, bestScore int, diag *s2Diag) {
	session.waitForBestMove()
	session.resultOnce.Do(func() {
		session.outputMu.Lock()
		defer session.outputMu.Unlock()
		if session.suppress.Load() {
			return
		}
		diag.report(output)
		uci.commitAndSendBestMoveLocked(session, output, bestMove, bestScore)
	})
}

// commitAndSendBestMoveLocked validates against the legal root snapshot, commits
// session-local game state, and writes exactly one final result. outputMu is held.
func (uci *UCIEngine) commitAndSendBestMoveLocked(session *uciSearchSession, output io.Writer, bestMove Move, bestScore int) {
	isLegal := false
	for _, move := range session.legalMoves {
		if bestMove == move {
			isLegal = true
			break
		}
	}
	if bestMove != EmptyMove && !isLegal {
		uci.debugLogger.Printf("search returned illegal move %s; using legal fallback", bestMove.ToString())
		bestMove = session.fallback
	}
	if bestMove == EmptyMove && !session.allowResignation {
		bestMove = session.fallback
	}

	uci.lifecycleMu.Lock()
	if uci.activeSearch == session {
		uci.lastScore = bestScore
		uci.movesPlayed = session.movesPlayed + 1
		uci.timeManager = session.timeManager
	}
	uci.lifecycleMu.Unlock()

	session.rootSearch.reportV2EvalCheck(output)
	if bestMove == EmptyMove {
		uci.sendUCIMessage(output, "bestmove (none)")
		return
	}
	uci.sendUCIMessage(output, fmt.Sprintf("bestmove %s", bestMove.ToString()))
}

// handleStop is the explicit UCI stop: it joins and retains the session's
// obligation to emit exactly one bestmove.
func (uci *UCIEngine) handleStop(_ io.Writer) {
	uci.joinSearch(false)
}

// joinSearch cancels and joins without holding lifecycleMu. A command that
// replaces a search lets it publish its bestmove first; EOF and quit suppress
// future output before cancellation. A write already in progress may finish;
// join guarantees no output after the caller mutates state or returns.
func (uci *UCIEngine) joinSearch(suppress bool) {
	uci.lifecycleMu.Lock()
	session := uci.activeSearch
	uci.lifecycleMu.Unlock()
	if session == nil {
		return
	}
	uci.stopSearchSession(session, suppress)
	uci.waitSearchDone(session)
}

func (uci *UCIEngine) waitSearchDone(session *uciSearchSession) {
	<-observeSearchDone(session, session.done, uci.beforeSearchDone)
}

// Return the observed channel as the operand of the join receive.
func observeSearchDone(session *uciSearchSession, done <-chan struct{}, observe func(*uciSearchSession, <-chan struct{})) <-chan struct{} {
	if observe != nil {
		observe(session, done)
	}
	return done
}

// stopSearchSession applies cancellation only while session is still the active
// identity. Suppression and RequestStop are published under lifecycleMu, so a
// delayed join for an old session can never stop a newly admitted search.
func (uci *UCIEngine) stopSearchSession(session *uciSearchSession, suppress bool) bool {
	uci.lifecycleMu.Lock()
	defer uci.lifecycleMu.Unlock()
	if uci.activeSearch != session {
		return false
	}
	uci.searchState = uciSearchStopping
	if suppress {
		session.suppressOutput()
	}
	session.cancel(uci.searcher)
	return true
}

// The clock was set at go receipt. A hit allows publication when that search
// returns, including when it already finished.
func (uci *UCIEngine) handlePonderHit(_ io.Writer) {
	uci.lifecycleMu.Lock()
	defer uci.lifecycleMu.Unlock()
	session := uci.activeSearch
	if session == nil || session.ponderHit == nil {
		return
	}
	select {
	case <-session.ponderHit:
	default:
		close(session.ponderHit)
	}
}

// handleQuit handles the quit command
func (uci *UCIEngine) handleQuit(output io.Writer) {
	uci.joinSearch(true)
	uci.lifecycleMu.Lock()
	uci.syzygy.tables.Close()
	uci.syzygy.tables = nil
	uci.lifecycleMu.Unlock()
	// The main loop should exit after this
}
