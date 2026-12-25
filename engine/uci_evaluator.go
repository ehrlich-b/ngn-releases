package engine

import (
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

const uciEvaluatorHCE = "hce"

type uciEvaluatorDefaults struct {
	backend, file           string
	useNNUE, pp3wideThreats bool
}
type uciEvaluatorConfig struct {
	backend, file, fileSHA256 string
	useNNUE                   bool
	usePP3WideThreats         bool
	pp3wideThreats            *pp3wideThreatWeights
	network                   *NGNN1Network
	sf17                      *sf17Network
	spec                      *EvalSpec
	scalePct                  float64
	sf17Post                  bool
}

func newUCIEvaluatorConfig() uciEvaluatorConfig { return uciEvaluatorConfig{backend: uciEvaluatorHCE} }
func (c uciEvaluatorConfig) backendName() string {
	if c.useNNUE {
		if c.network != nil {
			return c.network.backendName()
		}
		if c.sf17 != nil {
			return evaluatorBackendName(evaluatorBackendSF17)
		}
	}
	return uciEvaluatorHCE
}

func (uci *UCIEngine) ConfigureStartupEvaluator(backend, path string) error {
	backend = strings.ToLower(strings.TrimSpace(backend))
	path = strings.TrimSpace(path)
	if backend != "" && backend != uciEvaluatorHCE {
		return fmt.Errorf("only hce is supported")
	}
	if path != "" && !strings.EqualFold(path, "<empty>") {
		return fmt.Errorf("external evaluator files are unsupported")
	}
	if err := uci.searcher.SelectHCEEvaluator(); err != nil {
		return err
	}
	uci.lifecycleMu.Lock()
	uci.evaluatorConfig = newUCIEvaluatorConfig()
	uci.startupDefaults = uciEvaluatorDefaults{backend: uciEvaluatorHCE}
	uci.researchEvaluatorLocked = true
	uci.lifecycleMu.Unlock()
	return nil
}

// ConfigureEmbeddedNNUEStartup selects the embedded network before Run. An empty,
// <empty> or <embedded> EvalFile reselects it, so GUIs that echo option defaults
// keep the network; UseNNUE=false still selects the HCE. An embedded NGP2 v4
// network carries its own threat table and can only be selected with
// PP3WideThreats=true, so that option starts, and is advertised, as true.
func (uci *UCIEngine) ConfigureEmbeddedNNUEStartup() error {
	network, err := LoadDefaultNet()
	if err != nil {
		return err
	}
	return uci.configureEmbeddedNNUE(network)
}

func (uci *UCIEngine) configureEmbeddedNNUE(network *NGNN1Network) error {
	if err := uci.searcher.SelectNGNN1Evaluator(network); err != nil {
		return err
	}
	wide := network.fileThreats() != nil
	uci.lifecycleMu.Lock()
	uci.evaluatorConfig = uciEvaluatorConfig{backend: uciEvaluatorHCE, file: DefaultNetName, useNNUE: true, usePP3WideThreats: wide, network: network}
	uci.startupDefaults = uciEvaluatorDefaults{backend: uciEvaluatorHCE, file: DefaultNetName, useNNUE: true, pp3wideThreats: wide}
	uci.embeddedNet = network
	uci.researchEvaluatorLocked = true
	uci.lifecycleMu.Unlock()
	return nil
}

func (uci *UCIEngine) evaluatorConfigSnapshot() uciEvaluatorConfig {
	uci.lifecycleMu.Lock()
	defer uci.lifecycleMu.Unlock()
	config := uci.evaluatorConfig
	if config.backend == "" {
		config.backend = uciEvaluatorHCE
	}
	return config
}

func (uci *UCIEngine) sendEvalOptionError(output io.Writer, format string, args ...interface{}) {
	uci.sendUCIMessage(output, fmt.Sprintf("info string error eval option: "+format, args...))
}

func (uci *UCIEngine) handleEvalBackendOption(value string, output io.Writer) {
	uci.sendEvalOptionError(output, "evaluator selection is locked to hce")
}
func (uci *UCIEngine) handleEvalFileOption(value string, output io.Writer) {
	uci.joinSearch(true)
	path := strings.TrimSpace(value)
	if strings.EqualFold(path, "<empty>") {
		path = ""
	}
	config := uci.evaluatorConfigSnapshot()
	uci.loadEvaluatorConfig(config, path, output)
}

func (uci *UCIEngine) handleEvalSpecOption(value string, output io.Writer) {
	path := strings.TrimSpace(value)
	var spec *EvalSpec
	var err error
	if path != "" && !strings.EqualFold(path, "<empty>") {
		var parsed EvalSpec
		parsed, err = loadEvalSpec(path)
		if err == nil {
			spec = &parsed
		}
	}
	// Staging a descriptor leaves the active weights alone.
	uci.lifecycleMu.Lock()
	previous := uci.evaluatorConfig.spec
	// On rejection, invalidate a staged NGP1 descriptor and retain legacy descriptors.
	if err == nil || (previous != nil && previous.Encoding == pairedEncoding) {
		uci.evaluatorConfig.spec = spec
	}
	uci.lifecycleMu.Unlock()
	if err != nil {
		uci.sendEvalOptionError(output, "%v", err)
	}
}

func (uci *UCIEngine) loadEvaluatorConfig(config uciEvaluatorConfig, path string, output io.Writer) {
	uci.lifecycleMu.Lock()
	embedded := uci.embeddedNet
	uci.lifecycleMu.Unlock()
	config.file, config.fileSHA256, config.network, config.sf17 = path, "", nil, nil
	if embedded != nil && (path == "" || strings.EqualFold(path, DefaultNetName)) {
		config.network, config.file = embedded, DefaultNetName
	} else if path != "" {
		net, err := loadEvalFile(path, config.spec)
		if err != nil {
			uci.sendEvalOptionError(output, "%v; keeping current evaluator", err)
			return
		}
		config.network, config.sf17, config.fileSHA256 = net.ngn, net.sf17, net.sha256
	}
	if err := uci.selectNNUEConfig(config); err != nil {
		uci.sendEvalOptionError(output, "%v; keeping current evaluator", err)
		return
	}
	uci.lifecycleMu.Lock()
	uci.evaluatorConfig = config
	uci.lifecycleMu.Unlock()
}

func (uci *UCIEngine) handleSF17Option(name, value string, output io.Writer) {
	value = strings.ToLower(strings.TrimSpace(value))
	config := uci.evaluatorConfigSnapshot()
	if name == "evalpost" {
		if value != "raw" && value != "sf17" {
			uci.sendEvalOptionError(output, "EvalPost expects raw or sf17")
			return
		}
		config.sf17Post = value == "sf17"
	} else {
		scale, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(scale) || scale <= 0 || scale > 10000 {
			uci.sendEvalOptionError(output, "EvalScalePct expects a percentage in (0, 10000]")
			return
		}
		config.scalePct = scale
	}
	uci.joinSearch(true)
	uci.lifecycleMu.Lock()
	uci.evaluatorConfig = config
	uci.lifecycleMu.Unlock()
	if config.useNNUE && config.sf17 != nil {
		uci.applyNNUEConfig(config, output)
	}
}

func (uci *UCIEngine) handleUseNNUEOption(value string, output io.Writer) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value != "true" && value != "false" {
		uci.sendEvalOptionError(output, "UseNNUE expects true or false")
		return
	}
	uci.joinSearch(true)
	uci.lifecycleMu.Lock()
	uci.evaluatorConfig.useNNUE = value == "true"
	config := uci.evaluatorConfig
	uci.lifecycleMu.Unlock()
	uci.applyNNUEConfig(config, output)
	if config.useNNUE && config.network == nil && config.sf17 == nil {
		uci.sendEvalOptionError(output, "UseNNUE has no valid EvalFile; using hce")
	}
}

func (uci *UCIEngine) applyNNUEConfig(config uciEvaluatorConfig, output io.Writer) {
	if err := uci.selectNNUEConfig(config); err != nil {
		uci.sendEvalOptionError(output, "%v", err)
	}
}

func (uci *UCIEngine) selectNNUEConfig(config uciEvaluatorConfig) error {
	if config.network != nil && config.network.fileThreats() != nil {
		if !config.usePP3WideThreats || config.pp3wideThreats != nil {
			return fmt.Errorf("NGP2 v4 requires PP3WideThreats=true without a side table")
		}
		if config.useNNUE {
			return uci.searcher.SelectNGNN1Evaluator(config.network)
		}
	}
	if config.useNNUE && config.sf17 != nil {
		scale := config.sf17.scale()
		if config.scalePct != 0 {
			scale = config.scalePct / 100
		}
		return uci.searcher.selectSF17Evaluator(config.sf17, scale, config.sf17Post)
	}
	if config.useNNUE && config.network != nil {
		var threats *pp3wideThreatWeights
		if config.usePP3WideThreats && config.network.hasPP3Wide() && supportedThreatWidth(config.network.hidden) {
			threats = config.pp3wideThreats
			if threats == nil {
				if config.network.hidden == 512 {
					threats = zero512()
				} else {
					threats = zero768()
				}
			} else if threats.width != config.network.hidden {
				return fmt.Errorf("PP3Wide threats: network width mismatch")
			}
		}
		return uci.searcher.selectNGNN1Evaluator(config.network, threats)
	}
	return uci.searcher.SelectHCEEvaluator()
}

func (uci *UCIEngine) handleEvalDiagnostic(output io.Writer, showFile bool) {
	uci.joinSearch(true)
	score, backend, err := uci.searcher.EvaluateSelected(uci.position)
	if err != nil {
		uci.sendUCIMessage(output, fmt.Sprintf("info string error eval: %v", err))
		return
	}
	policy := "base-SearchSTM"
	if backend == EvaluatorBackendPairedName {
		policy = "raw-NGP1"
	}
	if backend == EvaluatorBackendNGP2Name {
		policy = "raw-NGP2"
	}
	uci.sendUCIMessage(output, fmt.Sprintf(
		"info string eval backend %s score_cp %d pov side-to-move policy %s correction-history excluded",
		backend, score, policy,
	))
	if showFile && backend != uciEvaluatorHCE {
		config := uci.evaluatorConfigSnapshot()
		if config.fileSHA256 != "" {
			uci.sendUCIMessage(output, "info string eval sha256 "+config.fileSHA256)
		}
		uci.sendUCIMessage(output, "info string eval file "+config.file)
	}
	if sf17Available && backend == evaluatorBackendName(evaluatorBackendSF17) {
		uci.searcher.sessionMu.Lock()
		// EvaluateSelected refreshed this root under the same UCI command.
		psqt, positional := uci.searcher.worker.evaluator.sf17.raw(0, uci.position)
		uci.searcher.sessionMu.Unlock()
		uci.sendUCIMessage(output, fmt.Sprintf("info string sf17 raw psqt %d positional %d", psqt, positional))
	}
}

func (uci *UCIEngine) ConfigureHCEStartup() error {
	if err := uci.ConfigureStartupEvaluator(uciEvaluatorHCE, ""); err != nil {
		return err
	}
	uci.lifecycleMu.Lock()
	uci.researchEvaluatorLocked = true
	uci.lifecycleMu.Unlock()
	return nil
}

func (uci *UCIEngine) researchEvaluatorIsLocked() bool {
	uci.lifecycleMu.Lock()
	defer uci.lifecycleMu.Unlock()
	return uci.researchEvaluatorLocked
}

// SetPP3WideThreatWeights installs a private copy of the H768 or H512
// coefficients in T50416 row order. Nil restores the all-zero side table.
// The PP3WideThreats UCI option controls whether evaluation uses the table.
func (uci *UCIEngine) SetPP3WideThreatWeights(weights []int8) error {
	var table *pp3wideThreatWeights
	if weights != nil {
		width := len(weights) / pp3wideThreatFeatures
		if !supportedThreatWidth(width) || len(weights) != width*pp3wideThreatFeatures {
			return fmt.Errorf("PP3Wide threats: expected 50416 rows of width 512 or 768")
		}
		for _, w := range weights {
			if w < -126 || w > 126 {
				return fmt.Errorf("PP3Wide threats: coefficient outside [-126,126]")
			}
		}
		table = &pp3wideThreatWeights{width, append([]int8(nil), weights...)}
	}
	uci.joinSearch(true)
	config := uci.evaluatorConfigSnapshot()
	config.pp3wideThreats = table
	return uci.commitThreatConfig(config)
}

func (uci *UCIEngine) handlePP3WideThreatsOption(value string, output io.Writer) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value != "true" && value != "false" {
		uci.sendEvalOptionError(output, "PP3WideThreats expects true or false")
		return
	}
	uci.joinSearch(true)
	config := uci.evaluatorConfigSnapshot()
	config.usePP3WideThreats = value == "true"
	if err := uci.commitThreatConfig(config); err != nil {
		uci.sendEvalOptionError(output, "%v", err)
	}
}

func (uci *UCIEngine) commitThreatConfig(config uciEvaluatorConfig) error {
	if err := uci.selectNNUEConfig(config); err != nil {
		return err
	}
	uci.lifecycleMu.Lock()
	uci.evaluatorConfig = config
	uci.lifecycleMu.Unlock()
	return nil
}
