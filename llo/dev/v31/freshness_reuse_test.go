package llo

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// selectFreshContributionsPerStream calls selectFreshContributions once per
// stream, so no verdict is shared between streams.
func selectFreshContributionsPerStream(
	byStream map[llotypes.StreamID][]streamContribution,
	seqNr, roundTs uint64,
	window []uint64,
	roundInterval time.Duration,
	minContributions int,
) (map[llotypes.StreamID][]protocol.StreamValue, freshnessStats) {
	out := make(map[llotypes.StreamID][]protocol.StreamValue, len(byStream))
	_, stats := selectFreshContributions(nil, seqNr, roundTs, window, roundInterval, minContributions)
	for sid, contributions := range byStream {
		one := map[llotypes.StreamID][]streamContribution{sid: contributions}
		values, s := selectFreshContributions(one, seqNr, roundTs, window, roundInterval, minContributions)
		out[sid] = values[sid]
		stats.streamsFiltered += s.streamsFiltered
		stats.contributionsStale += s.contributionsStale
		stats.staleByRounds += s.staleByRounds
		stats.staleByTime += s.staleByTime
		stats.contributionsLagging += s.contributionsLagging
	}
	return out, stats
}

// Streams usually share their contributors' (cycle, read time) pairs. Each
// case starts every stream from one set of observers, then drops, reorders or
// shifts the read time of some contributions.
func Test_selectFreshContributions_MatchesPerStream(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	sec := uint64(time.Second)
	const seqNr = uint64(40)
	for iter := range 400 {
		window := make([]uint64, 0, agreedTimestampWindow)
		ts := uint64(1000) * sec
		for range agreedTimestampWindow {
			ts += uint64(rng.IntN(3)) * sec / 2 //nolint:gosec // G115 non-negative
			window = append(window, ts)
		}
		roundTs := window[len(window)-1] + uint64(rng.IntN(4))*sec*uint64(MaxStreamValueAgeIntervals)/2 //nolint:gosec // G115 non-negative
		interval := time.Duration(rng.IntN(3)) * time.Second / 2
		n := 1 + rng.IntN(10)
		minContributions := rng.IntN(n + 1)

		type observer struct{ cycle, observed uint64 }
		observers := make([]observer, n)
		for i := range observers {
			observers[i].cycle = seqNr + 1 - uint64(rng.IntN(agreedTimestampWindow+2)) //nolint:gosec // G115 non-negative
			if rng.IntN(3) > 0 {
				observers[i].observed = window[0] + uint64(rng.IntN(int(roundTs-window[0]+sec))) //nolint:gosec // G115 bounded by the window span
			}
		}
		in := make(map[llotypes.StreamID][]streamContribution)
		for sid := range llotypes.StreamID(1 + rng.IntN(30)) { //nolint:gosec // G115 bounded by the case
			var cs []streamContribution
			for _, o := range observers {
				if rng.IntN(8) == 0 {
					continue
				}
				if rng.IntN(16) == 0 {
					o.observed += sec
				}
				cs = append(cs, streamContribution{
					value:                  protocol.ToDecimal(decimal.NewFromInt(rng.Int64N(100))),
					cycleStartSeqNr:        o.cycle,
					observedTimestampNanos: o.observed,
				})
			}
			if rng.IntN(8) == 0 {
				rng.Shuffle(len(cs), func(i, j int) { cs[i], cs[j] = cs[j], cs[i] })
			}
			in[sid] = cs
		}

		want, wantStats := selectFreshContributionsPerStream(in, seqNr, roundTs, window, interval, minContributions)
		got, gotStats := selectFreshContributions(in, seqNr, roundTs, window, interval, minContributions)
		require.Equal(t, wantStats, gotStats, "iteration %d", iter)
		require.Len(t, got, len(want), "iteration %d", iter)
		for sid, w := range want {
			g := got[sid]
			require.Len(t, g, len(w), "iteration %d stream %d", iter, sid)
			for i := range w {
				require.Same(t, w[i], g[i], "iteration %d stream %d value %d", iter, sid, i)
			}
		}
	}
}

// A bucket can hold verdicts for different contribution times when their
// hashes collide. findVerdict must return only the one whose times match.
func Test_findVerdict_SkipsCollidingVerdicts(t *testing.T) {
	judge := func(cs []streamContribution) *freshnessVerdict {
		return judgeContributions(cs, 40, 0, nil, 0, 0, 0)
	}
	a := []streamContribution{{cycleStartSeqNr: 38, observedTimestampNanos: 1}, {cycleStartSeqNr: 39, observedTimestampNanos: 2}}
	b := []streamContribution{{cycleStartSeqNr: 38, observedTimestampNanos: 1}, {cycleStartSeqNr: 39, observedTimestampNanos: 3}}
	c := []streamContribution{{cycleStartSeqNr: 38, observedTimestampNanos: 1}}
	va, vb := judge(a), judge(b)
	bucket := []*freshnessVerdict{va, vb}

	require.Same(t, va, findVerdict(bucket, a))
	require.Same(t, vb, findVerdict(bucket, b))
	require.Nil(t, findVerdict(bucket, c))
}
