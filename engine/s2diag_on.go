//go:build ngn_s2_diag

package engine

import (
	"fmt"
	"io"
	"strings"
)

const s2DiagEnabled = true

type s2Diag [8][s2EventCount]uint64

var s2DiagNames = [s2EventCount]string{
	s2Entries:          "entries",
	s2IIRPVReductions:  "iir_pv_reductions",
	s2Children:         "children",
	s2TTProbes:         "tt_probes",
	s2TTHits:           "tt_hits",
	s2TTCuts:           "tt_cuts",
	s2BetaCuts:         "beta_cuts",
	s2FirstCuts:        "first_move_cuts",
	s2RazorTries:       "razor_tries",
	s2RazorHits:        "razor_hits",
	s2RFPTries:         "rfp_tries",
	s2RFPHits:          "rfp_hits",
	s2NullTries:        "null_tries",
	s2NullHits:         "null_hits",
	s2ProbCutTries:     "probcut_tries",
	s2ProbCutHits:      "probcut_hits",
	s2LMPTries:         "lmp_tries",
	s2LMPHits:          "lmp_hits",
	s2LMPSkips:         "lmp_quiets_skipped",
	s2FutilityTries:    "futility_tries",
	s2FutilityHits:     "futility_hits",
	s2FutilitySkips:    "futility_quiets_skipped",
	s2HistoryTries:     "history_tries",
	s2HistoryHits:      "history_hits",
	s2QuietSEETries:    "quiet_see_tries",
	s2QuietSEEHits:     "quiet_see_hits",
	s2NoisySEETries:    "noisy_see_tries",
	s2NoisySEEHits:     "noisy_see_hits",
	s2BNFPTries:        "bnfp_tries",
	s2BNFPHits:         "bnfp_hits",
	s2GoodNoisyFPTries: "good_noisy_fp_tries",
	s2GoodNoisyFPHits:  "good_noisy_fp_hits",
	s2GoodCaptFPTries:  "good_capt_fp_tries",
	s2GoodCaptFPHits:   "good_capt_fp_hits",
	s2QInCheck:         "in_check",
	s2QStandTries:      "stand_pat_tries",
	s2QStandHits:       "stand_pat_hits",
	s2QDeltaTries:      "delta_tries",
	s2QDeltaHits:       "delta_hits",
	s2QSEETries:        "see_tries",
	s2QSEEHits:         "see_hits",
	s2QEvasionTries:    "evasion_tries",
	s2QEvasionPruned:   "evasion_pruned",
	s2QEvasionSearched: "evasion_searched",

	s2QuietSEESafeEligible: "quiet_see_safe_eligible",
	s2QuietSEESafeSkips:    "quiet_see_safe_skips",

	s2SingularTries:      "singular_tries",
	s2SingularExtensions: "singular_extensions",
	s2LMRReductionSum:    "lmr_reduction_sum",
	s2LMRSearches:        "lmr_searches",
	s2BNFPSkips:          "bnfp_skips",

	s2QLateEligible: "eligible",
	s2QLateSkips:    "skips",
}

func (d *s2Diag) add(depth int, event s2DiagEvent, count uint64) {
	// Direct picker callers may omit diagnostics.
	if d != nil {
		d[min(depth, len(d)-1)][event] += count
	}
}

// Count pseudo-legal quiets suppressed before the picker generates its quiet stage.
// Use a separate buffer so diagnostic generation cannot affect move ordering.
func (d *s2Diag) skipQuietStage(depth int, event s2DiagEvent, p *v2Picker, pos *Position) {
	var moves [len(p.moves)]Move
	n := generateQuietsIntoBuffer(pos, moves[:])
	for _, move := range moves[:n] {
		if p.ttYielded && move == p.ttMove {
			n--
			break
		}
	}
	d.add(depth, event, uint64(n))
}

func (d *s2Diag) merge(other *s2Diag) {
	for depth := range d {
		for event, count := range other[depth] {
			d[depth][event] += count
		}
	}
}

func (d *s2Diag) report(out io.Writer) {
	if d == nil {
		d = &s2Diag{}
	}
	// Keep the bucket schema stable for existing diagnostic consumers.
	fmt.Fprintf(out, "info string s2diag_qlate_capture eligible=%d skips=%d\n", d[0][s2QLateEligible], d[0][s2QLateSkips])
	for depth, counts := range d {
		fmt.Fprintf(out, "info string s2diag_lmr depth=%d reduced=%d extended=%d\n", depth, counts[s2LMRReductionSum], counts[s2LMRExtensionSum])
		var line strings.Builder
		fmt.Fprintf(&line, "info string s2diag_bucket depth=%d", depth)
		for event, name := range s2DiagNames[:s2QLateEligible] {
			if s2DiagEvent(event) == s2LMRReductionSum {
				// Preserve the signed bucket statistic without unsigned underflow.
				fmt.Fprintf(&line, " %s=%d", name, int64(counts[event])-int64(counts[s2LMRExtensionSum]))
			} else {
				fmt.Fprintf(&line, " %s=%d", name, counts[event])
			}
		}
		fmt.Fprintln(out, line.String())
	}
}

func (d *s2Diag) qLateCaptureCounts() (uint64, uint64) {
	return d[0][s2QLateEligible], d[0][s2QLateSkips]
}
