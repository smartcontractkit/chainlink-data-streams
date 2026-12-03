package llo

import (
	"cmp"
	"math"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// Stream value freshness.
//
// Every stream value reaches the state transition through a blob gathered by
// the sender's blob pump some rounds earlier. The pump cannot judge on its own
// whether those values are still fresh: a decision taken on one node, from that
// node's clock, is invisible to its peers and withholds the node's values with
// no trace in consensus. The state transition judges instead, from replicated
// data only, so every oracle keeps the same contributions.
//
// A contribution carries the seqNr its cycle started in (CycleStartSeqNr). Two
// ages are derived from it, both from consensus data:
//
//   - round age: seqNr - cycleStartSeqNr, bounded by MaxStreamValueAgeRounds.
//     This is the bound the pump's local round gate used to enforce, now
//     visible to every oracle.
//   - time age: roundTs - agreedTs[cycleStartSeqNr], bounded by
//     MaxStreamValueAgeRounds round intervals. The agreed timestamp of the
//     cycle's round is a lower bound on when the values were gathered, since
//     the cycle started after the previous round committed. It catches a stall:
//     seqNr stands still while time passes, so round age alone would call
//     values gathered before the stall one round old.
//
// A cycle that started before the window has no known timestamp. The oldest
// window entry stands in for it, which can only understate the age because
// agreed timestamps never decrease: agreedObservationTimestamp holds the
// previous one against a regressing median. The time bound is skipped while the
// round interval is unknown. It is also weak while the window is short, since
// a window of two entries can estimate the interval from a stall gap alone.
// That only happens in the first rounds after a fresh state.
//
// Contributions stale by rounds or by time are never aggregated: after a DON
// wide stall every contribution is old, and admitting them would report
// pre-stall values under the post-stall timestamp. The stream has no aggregate
// that round instead, as it had when the pump withheld the snapshot.
//
// Within that limit, a stream aggregates only the contributions close to its
// freshest ones. Let pivot be the minContributions-th freshest contribution.
// A contribution more than lagSlackRounds rounds or one round interval older
// than the pivot is lagging and left out. The limit follows the DON's actual
// cadence and cycle length: when every node is fast, a snapshot reused by a
// slow node does not pull the aggregate back, and when every node is slow the
// pivot is old too and nothing is left out. A stream whose within limit
// contributions cannot reach minContributions keeps them all.
//
// A per stream fallback keeps liveness only where the age is unknown: when the
// fresh contributions cannot reach minContributions, the freshest ones whose
// cycle started before the agreed timestamp window are aggregated too, only as
// many as it takes to reach it. That happens during the first rounds after a
// fresh state, while the window fills.
//
// There is no persisted freshness state and no mode.
//
// The agreed timestamps come from a window the hot state carries, one entry
// per recent round. The same window yields a replicated estimate of the round
// interval, so the time bound tracks the DON's real cadence. The configured
// DeltaRound is only a floor: libocr documents it as a lower bound on the
// round interval, and it may be zero.
const (
	// MaxStreamValueAgeRounds limits, in rounds and in round intervals, how old
	// a contribution's values may be at the round that aggregates them. The
	// blob pump uses the same limit as its reuse horizon: a snapshot gathered
	// during round N is offered at N+1 through N+MaxStreamValueAgeRounds and
	// its blob expires then (see isWithinReuseHorizon). The pump offers
	// everything the round limit accepts, and the time limit decides the rest.
	MaxStreamValueAgeRounds = 6
	// lagSlackRounds is how many rounds older than a stream's pivot
	// contribution a contribution may be and still aggregate. The time slack is
	// one round interval.
	lagSlackRounds = 1
	// agreedTimestampWindow is how many recent agreed timestamps the hot state
	// keeps. It must cover every cycleStartSeqNr a fresh contribution may carry.
	agreedTimestampWindow = MaxStreamValueAgeRounds + 1
)

// streamContribution is one oracle's value for one stream, kept apart from the
// other oracles' values until freshness is decided.
type streamContribution struct {
	value           protocol.StreamValue
	cycleStartSeqNr uint64
}

// freshnessStats is what one round's selection did, for logs and telemetry.
type freshnessStats struct {
	// streamsFiltered is how many streams aggregated fresh contributions only,
	// leaving at least one stale contribution out.
	streamsFiltered int
	// streamsFallenBack is how many streams re-admitted contributions of unknown
	// age because the fresh ones missed minContributions.
	streamsFallenBack int
	// contributionsStale is how many contributions were judged stale, whether
	// or not the fallback let them in.
	contributionsStale int
	// staleByRounds, staleByTime and staleBeforeWindow split contributionsStale.
	// The time bound is checked first, so a contribution past both bounds counts
	// as stale by time.
	staleByRounds     int
	staleByTime       int
	staleBeforeWindow int
	// contributionsLagging is how many contributions within the age limit were
	// left out for lagging behind their pivot. They are not counted as stale.
	contributionsLagging int
	maxStreamValueAge    time.Duration
	roundInterval        time.Duration
}

func (s freshnessStats) any() bool {
	return s.streamsFiltered > 0 || s.streamsFallenBack > 0 || s.contributionsStale > 0 || s.contributionsLagging > 0
}

// appendAgreedTimestamp returns the window for a round whose agreed timestamp
// is ts, given the previous round's window: ts appended, oldest entries
// dropped beyond agreedTimestampWindow. The result never aliases prev.
func appendAgreedTimestamp(prev []uint64, ts uint64) []uint64 {
	n := min(len(prev)+1, agreedTimestampWindow)
	window := make([]uint64, 0, n)
	window = append(window, prev[max(0, len(prev)+1-n):]...)
	return append(window, ts)
}

// agreedTimestampAt returns the agreed timestamp of round at from a window
// whose last entry belongs to round seqNr. ok is false when at is outside the
// window.
func agreedTimestampAt(window []uint64, seqNr, at uint64) (uint64, bool) {
	if at > seqNr || seqNr-at >= uint64(len(window)) {
		return 0, false
	}
	return window[len(window)-1-int(seqNr-at)], true
}

// roundIntervalEstimate is the median of the nonzero intervals between the
// consecutive agreed timestamps of the window, floored at the configured
// DeltaRound. The median absorbs the one wide gap a stall leaves. Zero when
// fewer than two timestamps are known or every interval is zero, which happens
// while the agreed timestamp is held against a regressing median: the cadence
// is unknown and no time bound applies.
func roundIntervalEstimate(window []uint64, configured time.Duration) time.Duration {
	intervals := make([]uint64, 0, len(window))
	for i := 1; i < len(window); i++ {
		if window[i] > window[i-1] {
			intervals = append(intervals, window[i]-window[i-1])
		}
	}
	if len(intervals) == 0 {
		return 0
	}
	sort.Slice(intervals, func(i, j int) bool { return intervals[i] < intervals[j] })
	median := time.Duration(min(intervals[len(intervals)/2], uint64(math.MaxInt64))) //nolint:gosec // G115 clamped
	return max(median, configured)
}

// selectFreshContributions decides, per stream, which contributions this round
// aggregates. A contribution is fresh when its round age and its time age are
// both within bound. A roundInterval of zero disables the time bound and the
// time slack. See the package comment above. When the fresh set reaches
// minContributions, the contributions lagging behind the pivot are left out.
// Otherwise the freshest contributions within the age limit are re-admitted,
// only as many as it takes to reach it.
//
// Every input is replicated: seqNr, the agreed timestamps, the configured
// interval from the shared OCR config, and a cycle start seqNr the sender can
// only choose within the window. The result is therefore the same on every
// oracle.
func selectFreshContributions(
	byStream map[llotypes.StreamID][]streamContribution,
	seqNr uint64,
	roundTs uint64,
	window []uint64,
	roundInterval time.Duration,
	minContributions int,
) (map[llotypes.StreamID][]protocol.StreamValue, freshnessStats) {
	maxAge := uint64(MaxStreamValueAgeRounds * roundInterval)                                       //nolint:gosec // G115 positive duration
	stats := freshnessStats{maxStreamValueAge: time.Duration(maxAge), roundInterval: roundInterval} //nolint:gosec // G115 bounded above
	out := make(map[llotypes.StreamID][]protocol.StreamValue, len(byStream))

	for sid, contributions := range byStream {
		// keep marks the contributions this stream aggregates. spare lists, by
		// index, the ones the fallback may add. These are the contributions of
		// unknown age. Stale by rounds or time never comes back.
		keep := make([]bool, len(contributions))
		spare := make([]int, 0, len(contributions))
		fresh := make([]int, 0, len(contributions))
		freshTs := make([]uint64, len(contributions))
		for i, c := range contributions {
			// A cycle that started before the window has no known timestamp, but
			// the oldest entry bounds it from above, so the age is at least
			// roundTs minus that entry.
			cycleTs, inWindow := agreedTimestampAt(window, seqNr, c.cycleStartSeqNr)
			ageKnown := inWindow
			if !inWindow && c.cycleStartSeqNr <= seqNr && len(window) > 0 {
				cycleTs, ageKnown = window[0], true
			}
			switch {
			case ageKnown && maxAge > 0 && roundTs > cycleTs && roundTs-cycleTs > maxAge:
				stats.staleByTime++
			case c.cycleStartSeqNr > seqNr || seqNr-c.cycleStartSeqNr > MaxStreamValueAgeRounds:
				stats.staleByRounds++
			case !inWindow:
				stats.staleBeforeWindow++
				spare = append(spare, i)
			default:
				keep[i] = true
				fresh = append(fresh, i)
				freshTs[i] = cycleTs
			}
		}
		stats.contributionsLagging += leaveOutLagging(contributions, fresh, freshTs, keep, roundInterval, minContributions)
		stale := len(contributions) - len(fresh)
		stats.contributionsStale += stale
		missing := minContributions - len(fresh)
		switch {
		case stale == 0:
		case missing > 0 && len(spare) > 0:
			// Freshest first. The sort is stable, so equal ages keep their input
			// order.
			slices.SortStableFunc(spare, func(x, y int) int {
				return cmp.Compare(contributions[y].cycleStartSeqNr, contributions[x].cycleStartSeqNr)
			})
			for _, i := range spare[:min(missing, len(spare))] {
				keep[i] = true
			}
			stats.streamsFallenBack++
		default:
			stats.streamsFiltered++
		}
		values := make([]protocol.StreamValue, 0, len(contributions))
		for i, c := range contributions {
			if keep[i] {
				values = append(values, c.value)
			}
		}
		out[sid] = values
	}
	return out, stats
}

// leaveOutLagging clears keep for the fresh contributions more than
// lagSlackRounds rounds, or more than one roundInterval, older than the
// minContributions-th freshest one, and returns how many it cleared. It leaves
// everything in when fresh cannot reach minContributions. fresh lists indexes
// into contributions and is reordered, freshest first. ts holds the agreed
// timestamp of each fresh contribution's cycle start round.
func leaveOutLagging(contributions []streamContribution, fresh []int, ts []uint64, keep []bool, roundInterval time.Duration, minContributions int) int {
	if minContributions <= 0 || len(fresh) <= minContributions {
		return 0
	}
	slices.SortStableFunc(fresh, func(x, y int) int {
		return cmp.Compare(contributions[y].cycleStartSeqNr, contributions[x].cycleStartSeqNr)
	})
	pivot := fresh[minContributions-1]
	slack := uint64(roundInterval) //nolint:gosec // G115 positive duration
	lagging := 0
	for _, i := range fresh[minContributions:] {
		byRounds := contributions[i].cycleStartSeqNr+lagSlackRounds < contributions[pivot].cycleStartSeqNr
		byTime := slack > 0 && ts[i]+slack < ts[pivot]
		if byRounds || byTime {
			keep[i] = false
			lagging++
		}
	}
	return lagging
}

// Freshness metrics. Node-local observations with no effect on consensus. The
// fallback counter is the signal that the bounds are too tight for a DON:
// streams falling back every round aggregate stale values with no other trace.
var (
	freshnessStaleContributionsMetric = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "freshness",
		Name:      "stale_contributions_total",
		Help:      "Stream value contributions judged stale by the state transition.",
	}, []string{"donID", "reason"})
	freshnessFallbackStreamsMetric = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "freshness",
		Name:      "fallback_streams_total",
		Help:      "Streams that re-admitted contributions of unknown age because the fresh ones could not reach min contributions.",
	}, []string{"donID"})
	freshnessLaggingContributionsMetric = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "freshness",
		Name:      "lagging_contributions_total",
		Help:      "Stream value contributions within the age limit left out for lagging behind the freshest ones of their stream.",
	}, []string{"donID"})
	freshnessRoundIntervalMetric = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "llo",
		Subsystem: "freshness",
		Name:      "round_interval_seconds",
		Help:      "Round interval estimated from the agreed timestamps of recent rounds, as used for the stream value age bound.",
	}, []string{"donID"})
)

// freshnessMetrics holds the label children for one DON, resolved once at
// plugin construction so the state transition does no label lookup per round.
type freshnessMetrics struct {
	staleByRounds, staleByTime, staleBeforeWindow, fallbackStreams, lagging prometheus.Counter
	roundInterval                                                           prometheus.Gauge
}

func newFreshnessMetrics(donID uint32) *freshnessMetrics {
	don := strconv.FormatUint(uint64(donID), 10)
	return &freshnessMetrics{
		staleByRounds:     freshnessStaleContributionsMetric.WithLabelValues(don, "rounds"),
		staleByTime:       freshnessStaleContributionsMetric.WithLabelValues(don, "time"),
		staleBeforeWindow: freshnessStaleContributionsMetric.WithLabelValues(don, "window"),
		fallbackStreams:   freshnessFallbackStreamsMetric.WithLabelValues(don),
		lagging:           freshnessLaggingContributionsMetric.WithLabelValues(don),
		roundInterval:     freshnessRoundIntervalMetric.WithLabelValues(don),
	}
}

// record exports one round's stats. A nil receiver records nothing, for
// plugins built without the factory.
func (m *freshnessMetrics) record(s freshnessStats) {
	if m == nil {
		return
	}
	if s.staleByRounds > 0 {
		m.staleByRounds.Add(float64(s.staleByRounds))
	}
	if s.staleByTime > 0 {
		m.staleByTime.Add(float64(s.staleByTime))
	}
	if s.staleBeforeWindow > 0 {
		m.staleBeforeWindow.Add(float64(s.staleBeforeWindow))
	}
	if s.streamsFallenBack > 0 {
		m.fallbackStreams.Add(float64(s.streamsFallenBack))
	}
	if s.contributionsLagging > 0 {
		m.lagging.Add(float64(s.contributionsLagging))
	}
	m.roundInterval.Set(s.roundInterval.Seconds())
}
