package llo

import (
	"fmt"
	"math/bits"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

var freshColumnsWindow = []uint64{4e9, 5e9, 6e9, 7e9, 8e9, 9e9, 10e9}

// unevenTally is 31 observations of 5000 streams, each leaving out a stream
// with probability missingPct percent, from cycles up to three rounds apart.
func unevenTally(missingPct int) *columnTally {
	r := rand.New(rand.NewPCG(33, 44))
	refs := make([]valuesRef, 31)
	for i := range refs {
		c := &decimalColumns{}
		for id := llotypes.StreamID(1); id <= 5000; id++ {
			if r.IntN(100) >= missingPct {
				c.ids = append(c.ids, id)
			}
		}
		refs[i] = valuesRef{cols: c, cycleStartSeqNr: 20 - uint64(i%4), observedTimestampNanos: 10e9} //nolint:gosec // G115 small constant
	}
	return tallyColumns(refs)
}

func BenchmarkSelectFreshColumns(b *testing.B) {
	for _, missing := range []int{0, 1, 10, 30} {
		t := unevenTally(missing)
		b.Run(fmt.Sprintf("missing=%d%%", missing), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				selectFreshColumns(t, 20, 10e9, freshColumnsWindow, time.Second, 11)
			}
		})
	}
}

// selectFreshColumns judges each observation once for the round. Over random
// inputs it must keep the same contributions and count the same stats as
// judgeContributions does stream by stream.
func TestSelectFreshColumns_MatchesPerStream(t *testing.T) {
	r := rand.New(rand.NewPCG(45, 56))
	for round := range 2000 {
		n := 1 + r.IntN(64)
		refs := make([]valuesRef, n)
		for i := range refs {
			refs[i] = valuesRef{cols: &decimalColumns{}, cycleStartSeqNr: 21 - uint64(r.IntN(10)), observedTimestampNanos: uint64(r.IntN(14)) * 1e9} //nolint:gosec // G115 small
		}
		tally := &columnTally{refs: refs, cols: make([]*decimalColumns, n), pos: make([][]int32, n), ids: make([]llotypes.StreamID, 100), carries: make([]uint64, 100)}
		for u := range tally.carries {
			tally.carries[u] = r.Uint64() >> (64 - n)
			if u > 0 && r.IntN(3) == 0 {
				// Dense coverage gives runs of streams with the same carriers.
				tally.carries[u] = tally.carries[u-1]
			}
		}
		interval := time.Duration(r.IntN(3)) * time.Second
		minContributions := r.IntN(n + 1)
		window := slices.Clone(freshColumnsWindow)
		if round%2 == 0 {
			window[4] = window[3]
		}
		maxAge := uint64(MaxStreamValueAgeIntervals * interval) //nolint:gosec // G115 small
		got, stats := selectFreshColumns(tally, 20, 10e9, window, interval, minContributions)
		var want freshnessStats
		for u, carriers := range tally.carries {
			var cs []streamContribution
			for b := carriers; b != 0; b &= b - 1 {
				ref := refs[bits.TrailingZeros64(b)]
				cs = append(cs, streamContribution{cycleStartSeqNr: ref.cycleStartSeqNr, observedTimestampNanos: ref.observedTimestampNanos})
			}
			v := judgeContributions(cs, 20, 10e9, window, interval, maxAge, minContributions)
			var keep uint64
			k := 0
			for b := carriers; b != 0; b &= b - 1 {
				if v.keep[k] {
					keep |= b & -b
				}
				k++
			}
			if keep != got.keep[u] {
				t.Fatalf("round %d stream %d: kept %b, per stream %b", round, u, got.keep[u], keep)
			}
			want.staleByRounds += v.staleByRounds
			want.staleByTime += v.staleByTime
			want.contributionsLagging += v.lagging
			if v.stale > 0 {
				want.contributionsStale += v.stale
				want.streamsFiltered++
			}
		}
		if stats.staleByRounds != want.staleByRounds || stats.staleByTime != want.staleByTime || stats.contributionsLagging != want.contributionsLagging ||
			stats.contributionsStale != want.contributionsStale || stats.streamsFiltered != want.streamsFiltered {
			t.Fatalf("round %d: stats %+v, per stream %+v", round, stats, want)
		}
	}
}
