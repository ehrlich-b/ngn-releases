//go:build !ngn_s2_diag

package engine

import "io"

const s2DiagEnabled = false

type s2Diag struct{}

func (*s2Diag) add(int, s2DiagEvent, uint64)                          {}
func (*s2Diag) skipQuietStage(int, s2DiagEvent, *v2Picker, *Position) {}
func (*s2Diag) merge(*s2Diag)                                         {}
func (*s2Diag) report(io.Writer)                                      {}

func (*s2Diag) qLateCaptureCounts() (uint64, uint64) { return 0, 0 }
