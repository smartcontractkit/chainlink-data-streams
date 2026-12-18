package calculated

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// BenchmarkStatefulRound measures the stateful step of a round: collect every
// call, admit and keep the keys, and advance each key once. It runs
// sequentially inside StateTransition, before any expression is evaluated, so
// its cost adds directly to the round.
//
// Each key is referenced by one channel making a two-stream TestAccumulate
// call, and the state carries across iterations as it does across rounds.
func BenchmarkStatefulRound(b *testing.B) {
	for _, keys := range []int{1, 32, protocol.MaxStatefulKeys} {
		b.Run(fmt.Sprintf("keys=%d", keys), func(b *testing.B) {
			expressions := make([]string, keys)
			for i := range keys {
				expressions[i] = fmt.Sprintf(`%s(s1, s2, "0x%064x", {step: "0.5"})`, testAccumulate, i)
			}
			defs := statefulDefs(expressions...)
			cache := protocol.NewOptsCache()
			cache.ResetTo(defs)
			aggregates := statefulAggregates(3, 4)
			states := newMapStates()
			lggr := logger.Nop()

			round := runStatefulFunctions(lggr, defs, aggregates, 1, cache, states)
			require.Len(b, round.results, keys)
			for _, result := range round.results {
				require.NoError(b, result.err)
			}

			b.ReportAllocs()
			for b.Loop() {
				runStatefulFunctions(lggr, defs, aggregates, 1, cache, states)
			}
			require.Len(b, states.m, keys)
		})
	}
}
