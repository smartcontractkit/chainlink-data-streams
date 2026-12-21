package llo

import (
	"math"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

var allResolutions = []protocol.TimeResolution{
	protocol.ResolutionSeconds,
	protocol.ResolutionMilliseconds,
	protocol.ResolutionMicroseconds,
	protocol.ResolutionNanoseconds,
}

// continuousGates is the rule intervalElapsed replaced: the interval measured
// in continuous nanoseconds from validAfter, plus distinct ticks of res.
func continuousGates(validAfterNs, obsTsNs, minReportIntervalNs uint64, res protocol.TimeResolution) bool {
	if obsTsNs < protocol.SaturatingAdd(validAfterNs, minReportIntervalNs) || obsTsNs <= validAfterNs {
		return false
	}
	return protocol.ConvertTimestamp(validAfterNs, res) < protocol.ConvertTimestamp(obsTsNs, res)
}

func Test_intervalElapsed(t *testing.T) {
	const s = uint64(time.Second)
	tests := []struct {
		name       string
		res        protocol.TimeResolution
		validAfter uint64
		obs        uint64
		interval   uint64
		want       bool
	}{
		{"seconds same timestamp", protocol.ResolutionSeconds, 10 * s, 10 * s, 0, false},
		{"seconds earlier observation", protocol.ResolutionSeconds, 10 * s, 9 * s, 0, false},
		{"seconds 1 ns before the next tick", protocol.ResolutionSeconds, 10 * s, 11*s - 1, 1, false},
		{"seconds at the next tick", protocol.ResolutionSeconds, 11*s - 1, 11 * s, 1, true},
		{"seconds interval 0 next tick", protocol.ResolutionSeconds, 10*s + 900_000_000, 11*s + 100_000_000, 0, true},
		{"seconds half tick rounds up to one", protocol.ResolutionSeconds, 10*s + 900_000_000, 11*s + 100_000_000, s / 2, true},
		// The drift case: under 1 s apart in continuous time, a tick apart in seconds.
		{"seconds one tick, under 1 s continuous", protocol.ResolutionSeconds, 10*s + 900_000_000, 11*s + 100_000_000, s, true},
		{"seconds one tick, same tick", protocol.ResolutionSeconds, 10*s + 100_000_000, 10*s + 900_000_000, s, false},
		{"seconds 1.5 s rounds up to two ticks, one apart", protocol.ResolutionSeconds, 10*s + 900_000_000, 11*s + 999_000_000, 3 * s / 2, false},
		{"seconds 1.5 s rounds up to two ticks, two apart", protocol.ResolutionSeconds, 10*s + 900_000_000, 12 * s, 3 * s / 2, true},
		{"seconds two ticks, one apart", protocol.ResolutionSeconds, 10 * s, 11*s + 999_999_999, 2 * s, false},
		{"seconds two ticks, two apart", protocol.ResolutionSeconds, 10*s + 999_999_999, 12 * s, 2 * s, true},
		{"seconds MaxUint64 interval", protocol.ResolutionSeconds, 10 * s, 1000 * s, math.MaxUint64, false},
		{"milliseconds same tick", protocol.ResolutionMilliseconds, 1_000_000, 1_999_999, 1, false},
		{"milliseconds next tick", protocol.ResolutionMilliseconds, 1_999_999, 2_000_000, 1, true},
		{"milliseconds 1 s interval, 999 ticks", protocol.ResolutionMilliseconds, 0, 999_999_999, s, false},
		{"milliseconds 1 s interval, 1000 ticks", protocol.ResolutionMilliseconds, 999_999, 1_000_000_000, s, true},
		{"microseconds same tick", protocol.ResolutionMicroseconds, 1_000, 1_999, 0, false},
		{"microseconds next tick", protocol.ResolutionMicroseconds, 1_999, 2_000, 0, true},
		{"nanoseconds interval 0", protocol.ResolutionNanoseconds, 10, 11, 0, true},
		{"nanoseconds interval 1", protocol.ResolutionNanoseconds, 10, 11, 1, true},
		{"nanoseconds interval 2, 1 apart", protocol.ResolutionNanoseconds, 10, 11, 2, false},
		{"nanoseconds interval 2, 2 apart", protocol.ResolutionNanoseconds, 10, 12, 2, true},
		{"nanoseconds MaxUint64 interval", protocol.ResolutionNanoseconds, 10, math.MaxUint64, math.MaxUint64, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, intervalElapsed(tc.validAfter, tc.obs, tc.interval, tc.res))
		})
	}
}

// Test_intervalElapsed_MatchesContinuousGates pins the cases where the tick
// count decides exactly as the continuous rule it replaced. A rolling upgrade
// without a protocol version gate is safe only while every DON is configured
// inside them: an interval of 1 ns at any resolution, or any interval at
// nanoseconds resolution.
func Test_intervalElapsed_MatchesContinuousGates(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	const base = uint64(1_700_000_000_000_000_000)
	check := func(t *testing.T, res protocol.TimeResolution, interval uint64) {
		for range 100_000 {
			validAfter := base + rng.Uint64N(uint64(10*time.Second))
			obs := validAfter - uint64(time.Second) + rng.Uint64N(uint64(3*time.Second))
			require.Equal(t,
				continuousGates(validAfter, obs, interval, res),
				intervalElapsed(validAfter, obs, interval, res),
				"res=%s validAfter=%d obs=%d interval=%d", res, validAfter, obs, interval)
		}
	}
	for _, res := range allResolutions {
		t.Run("1 ns at resolution "+strconv.Itoa(int(res)), func(t *testing.T) { check(t, res, 1) })
	}
	for _, interval := range []uint64{0, 1, 2, 999, uint64(time.Millisecond), uint64(time.Second), protocol.MaxDefaultMinReportIntervalNanoseconds} {
		t.Run("nanoseconds resolution, interval "+strconv.FormatUint(interval, 10), func(t *testing.T) {
			check(t, protocol.ResolutionNanoseconds, interval)
		})
	}
}

// Test_intervalElapsed_SecondsReplayHasNoSkips replays rounds every 250 ms
// with jitter and occasional slow rounds against a seconds resolution channel
// with a 1 s interval. Every second that has a round gets exactly one report.
// The continuous rule it replaced skips seconds on the same rounds.
func Test_intervalElapsed_SecondsReplayHasNoSkips(t *testing.T) {
	const (
		s        = uint64(time.Second)
		ms       = uint64(time.Millisecond)
		duration = 10_000 * s
		start    = uint64(1_700_000_000) * s
	)
	rng := rand.New(rand.NewPCG(3, 4))
	rounds := []uint64{}
	for ts := start; ts < start+duration; {
		rounds = append(rounds, ts)
		step := 150*ms + rng.Uint64N(200*ms) // 250 ms ± 100 ms
		if rng.IntN(50) == 0 {
			step = 400 * ms
		}
		ts += step
	}

	replay := func(gate func(validAfter, obs, interval uint64, res protocol.TimeResolution) bool) (reported map[uint64]int, roundSeconds map[uint64]bool) {
		reported = map[uint64]int{}
		roundSeconds = map[uint64]bool{}
		validAfter := start - 1
		for _, obs := range rounds {
			roundSeconds[obs/s] = true
			if gate(validAfter, obs, s, protocol.ResolutionSeconds) {
				reported[obs/s]++
				validAfter = obs
			}
		}
		return reported, roundSeconds
	}

	reported, roundSeconds := replay(intervalElapsed)
	for sec := range roundSeconds {
		require.Equal(t, 1, reported[sec], "second %d", sec)
	}
	require.Len(t, reported, len(roundSeconds))

	old, _ := replay(continuousGates)
	require.Greater(t, len(roundSeconds)-len(old), len(roundSeconds)/100,
		"the continuous rule is expected to skip seconds on these rounds")
}

// Test_IsReportable_SecondsIntervalCountsTicks drives isReportable with the
// DON 3 configuration: a seconds resolution channel and a 1 s interval. The
// round in the next second reports although it is under 1 s after validAfter.
func Test_IsReportable_SecondsIntervalCountsTicks(t *testing.T) {
	const (
		cid = llotypes.ChannelID(1)
		s   = uint64(time.Second)
		ms  = uint64(time.Millisecond)
	)
	one := protocol.ToDecimal(decimal.NewFromInt(1))
	out := precursor{
		LifeCycleStage: protocol.LifeCycleStageProduction,
		ChannelDefinitions: llotypes.ChannelDefinitions{cid: {
			ReportFormat: llotypes.ReportFormatEVMPremiumLegacy,
			Streams: []llotypes.Stream{
				{StreamID: 1, Aggregator: llotypes.AggregatorMedian},
				{StreamID: 2, Aggregator: llotypes.AggregatorMedian},
				{StreamID: 3, Aggregator: llotypes.AggregatorQuote},
			},
		}},
		ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{cid: 1_700_000_001*s + 840*ms},
		StreamAggregates: protocol.StreamAggregates{
			1: {llotypes.AggregatorMedian: one},
			2: {llotypes.AggregatorMedian: one},
			3: {llotypes.AggregatorQuote: &protocol.Quote{Bid: decimal.NewFromInt(1), Benchmark: decimal.NewFromInt(1), Ask: decimal.NewFromInt(1)}},
		},
	}
	cache := protocol.NewOptsCache()
	cache.ResetTo(out.ChannelDefinitions)

	for _, tc := range []struct {
		obs  uint64
		want bool
	}{
		{1_700_000_001*s + 999*ms, false}, // same second
		{1_700_000_002*s + 106*ms, true},  // next second, 266 ms after validAfter
		{1_700_000_002*s + 816*ms, true},
	} {
		o := out
		o.ObservationTimestampNanoseconds = tc.obs
		require.Equal(t, tc.want, o.isReportable(cid, s, 1, o.supportFor(4), cache, nil), "obs=%d", tc.obs)
	}
}
