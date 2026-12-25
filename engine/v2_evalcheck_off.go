//go:build !ngn_evalcheck

package engine

import "io"

const v2EvalCheckEnabled = false

type v2EvalCheckOptions struct{}
type v2EvalCheckScratch struct{}

func (*rootSearchOptions) startV2EvalCheck(io.Writer)    {}
func (*rootSearchOptions) reportV2EvalCheck(io.Writer)   {}
func (*SearchInfo) checkV2Eval(*v2State, *Position, int) {}
