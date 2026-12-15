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
// A contribution carries the seqNr its cycle started in (CycleStartSeqNr) and
// the sender's clock when Observe returned its values (the read time). Two
// ages are derived from them:
//
//   - round age: seqNr - cycleStartSeqNr, limited by MaxStreamValueAgeRounds.
//     This is the limit the pump's local round gate used to enforce, now
//     visible to every oracle.
//   - time age: roundTs minus the read time, limited by
//     MaxStreamValueAgeIntervals round intervals. The read time is capped at
//     roundTs, so a sender cannot claim a read after this round. It has no
//     lower clamp: a sender claiming an earlier read only ages its own
//     contribution, and a clamp to the cycle start's agreed timestamp would
//     hide the age of a snapshot gathered during an abandoned attempt, since
//     that timestamp belongs to the retry. A sender whose clock runs behind
//     the agreed median looks older by its skew. A blob without a read time
//     uses agreedTs[cycleStartSeqNr], a
//     lower bound on when the values were gathered, since the cycle started
//     after the previous round committed. Either way it catches a stall: seqNr
//     stands still while time passes, so round age alone would call values
//     gathered before the stall one round old.
//
// A contribution whose cycle started outside the window is stale by rounds.
// The window spans MaxStreamValueAgeRounds and starts at round 2, since round 1
// observes nothing and so starts no cycle. Every cycle start an honest sender
// may still offer is in it.
//
// Contributions stale by rounds or by time are never aggregated: after a DON
// wide stall every contribution is old, and admitting them would report
// pre-stall values under the post-stall timestamp. The stream has no aggregate
// that round instead, as it had when the pump withheld the snapshot.
//
// Within that limit, a stream aggregates only the contributions close to its
// freshest ones. Lagging compares the agreed timestamps of the cycle starts,
// not the read times, which come from each sender's clock and so differ by
// clock skew between honest nodes. Let pivot be the minContributions-th
// freshest contribution by that timestamp. A contribution whose cycle started
// more than one and a half round intervals before the pivot's is lagging and
// left out. The limit follows the DON's actual cadence and cycle length: when
// every node is fast, a snapshot reused by a slow node does not pull the
// aggregate back, and when every node is slow the pivot is old too and nothing
// is left out. A stream whose fresh contributions cannot reach minContributions
// keeps them all.
//
// While the round interval is unknown, in round 2 or while
// agreedObservationTimestamp holds the agreed timestamp against a regressing
// median for the whole window, nothing time based applies: no time limit and
// no lagging. The round limit still does. The time limit is also weak while the
// window is short, since a window of two entries can estimate the interval
// from a stall gap alone.
//
// There is no persisted freshness state and no mode.
//
// The agreed timestamps come from a window the hot state carries, one entry
// per recent round. The same window yields a replicated estimate of the round
// interval, so the time limit tracks the DON's real cadence. The configured
// DeltaRound is only a floor: libocr documents it as a lower bound on the
// round interval, and it may be zero.
const (
	// MaxStreamValueAgeRounds limits, in rounds, how old a contribution's cycle
	// may be at the round that aggregates it. It is the horizon of the values
	// in flight: the blob pump uses it as its reuse horizon, so a snapshot
	// gathered during round N is offered at N+1 through
	// N+MaxStreamValueAgeRounds (see isWithinReuseHorizon), and its blob
	// expires blobFetchMarginRounds later. It also sizes the agreed timestamp
	// window.
	MaxStreamValueAgeRounds = 6
	// MaxStreamValueAgeIntervals limits, in estimated round intervals, how long
	// before the aggregating round a contribution's values may have been read.
	// It is the freshness policy. A read follows its cycle start, so at
	// MaxStreamValueAgeRounds or above the time limit only catches stalls, and
	// below it the time limit decides freshness.
	MaxStreamValueAgeIntervals = 6
	// agreedTimestampWindow is how many recent agreed timestamps the hot state
	// keeps. It covers exactly the cycle starts within MaxStreamValueAgeRounds,
	// so the window lookup is the round check.
	agreedTimestampWindow = MaxStreamValueAgeRounds + 1
)

// streamContribution is one oracle's value for one stream, kept apart from the
// other oracles' values until freshness is decided.
type streamContribution struct {
	value           protocol.StreamValue
	cycleStartSeqNr uint64
	// observedTimestampNanos is the sender's read time, zero when its blob
	// predates the field.
	observedTimestampNanos uint64
}

// freshnessStats is what one round's selection did, for logs and telemetry.
type freshnessStats struct {
	// streamsFiltered is how many streams left at least one stale contribution
	// out.
	streamsFiltered int
	// contributionsStale is how many contributions were judged stale.
	contributionsStale int
	// staleByRounds and staleByTime split contributionsStale. A contribution
	// outside the window has no time age and counts as stale by rounds.
	staleByRounds int
	staleByTime   int
	// contributionsLagging is how many contributions within the age limit were
	// left out for lagging behind their pivot. They are not counted as stale.
	contributionsLagging int
	maxStreamValueAge    time.Duration
	roundInterval        time.Duration
}

func (s freshnessStats) any() bool {
	return s.contributionsStale > 0 || s.contributionsLagging > 0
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
// is unknown and no time limit applies.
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
// aggregates. A contribution is fresh when its cycle started within the window
// and its time age is within the limit. When the fresh set exceeds
// minContributions, the contributions lagging behind the pivot are left out.
// A roundInterval of zero disables the time limit and the lagging check. See
// the package comment above.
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
	maxAge := uint64(MaxStreamValueAgeIntervals * roundInterval)                                    //nolint:gosec // G115 positive duration
	stats := freshnessStats{maxStreamValueAge: time.Duration(maxAge), roundInterval: roundInterval} //nolint:gosec // G115 bounded above
	out := make(map[llotypes.StreamID][]protocol.StreamValue, len(byStream))

	// A contribution's cycle and read time are its observation's, so streams
	// with contributions from the same observations get the same verdict. Most
	// streams have a contribution from every observation. Verdicts are keyed by
	// a hash of the contribution times and every one is kept, so streams with
	// different contributors do not evict each other.
	verdicts := make(map[uint64][]*freshnessVerdict)
	for sid, contributions := range byStream {
		key := hashContributionTimes(contributions)
		v := findVerdict(verdicts[key], contributions)
		if v == nil {
			v = judgeContributions(contributions, seqNr, roundTs, window, roundInterval, maxAge, minContributions)
			verdicts[key] = append(verdicts[key], v)
		}
		stats.staleByRounds += v.staleByRounds
		stats.staleByTime += v.staleByTime
		stats.contributionsLagging += v.lagging
		if v.stale > 0 {
			stats.contributionsStale += v.stale
			stats.streamsFiltered++
		}
		values := make([]protocol.StreamValue, 0, v.kept)
		for i, c := range contributions {
			if v.keep[i] {
				values = append(values, c.value)
			}
		}
		out[sid] = values
	}
	return out, stats
}

// hashContributionTimes hashes the times of contributions in order with
// FNV-1a over their 64-bit words. The hash only picks the bucket. matches
// decides whether a cached verdict applies, so collisions cost a comparison
// and never a wrong verdict.
func hashContributionTimes(contributions []streamContribution) uint64 {
	const prime = 1099511628211
	h := uint64(14695981039346656037)
	for _, c := range contributions {
		h = (h ^ c.cycleStartSeqNr) * prime
		h = (h ^ c.observedTimestampNanos) * prime
	}
	return h
}

// findVerdict returns the verdict whose contribution times match
// contributions, or nil.
func findVerdict(verdicts []*freshnessVerdict, contributions []streamContribution) *freshnessVerdict {
	for _, v := range verdicts {
		if v.matches(contributions) {
			return v
		}
	}
	return nil
}

// contributionTime is what the freshness of a contribution depends on.
type contributionTime struct {
	cycleStartSeqNr, observedTimestampNanos uint64
}

// freshnessVerdict is the selection for one sequence of contribution times.
type freshnessVerdict struct {
	times []contributionTime
	// keep marks the contributions the stream aggregates.
	keep []bool
	// kept counts the true entries of keep.
	kept                                       int
	staleByRounds, staleByTime, stale, lagging int
}

// matches reports whether contributions have the same times, in the same
// order, as the ones v was judged on. Only then does v apply to them.
func (v *freshnessVerdict) matches(contributions []streamContribution) bool {
	if len(v.times) != len(contributions) {
		return false
	}
	for i, c := range contributions {
		if v.times[i] != (contributionTime{c.cycleStartSeqNr, c.observedTimestampNanos}) {
			return false
		}
	}
	return true
}

// judgeContributions selects the contributions of one stream: it drops those
// outside the window or older than maxAge, then leaves out the lagging ones.
func judgeContributions(contributions []streamContribution, seqNr, roundTs uint64, window []uint64, roundInterval time.Duration, maxAge uint64, minContributions int) *freshnessVerdict {
	v := &freshnessVerdict{
		times: make([]contributionTime, len(contributions)),
		keep:  make([]bool, len(contributions)),
	}
	fresh := make([]int, 0, len(contributions))
	freshTs := make([]uint64, len(contributions))
	for i, c := range contributions {
		v.times[i] = contributionTime{c.cycleStartSeqNr, c.observedTimestampNanos}
		cycleTs, inWindow := agreedTimestampAt(window, seqNr, c.cycleStartSeqNr)
		if !inWindow {
			v.staleByRounds++
			continue
		}
		readTs := readTimestamp(c.observedTimestampNanos, cycleTs, roundTs)
		if maxAge > 0 && roundTs > readTs && roundTs-readTs > maxAge {
			v.staleByTime++
			continue
		}
		v.keep[i] = true
		fresh = append(fresh, i)
		freshTs[i] = cycleTs
	}
	v.lagging = leaveOutLagging(contributions, fresh, freshTs, v.keep, roundInterval, minContributions)
	v.stale = len(contributions) - len(fresh)
	for _, k := range v.keep {
		if k {
			v.kept++
		}
	}
	return v
}

// readTimestamp returns the read time a contribution in the window is judged
// by: the sender's own, capped at roundTs, or cycleTs, the agreed timestamp of
// its cycle's round, when the blob carries none.
//
// There is no lower clamp. The agreed timestamp of a cycle start is that of
// the attempt that committed, so a snapshot gathered during an abandoned
// attempt of the same seqNr would be lifted to the retry's time and its age
// hidden. A sender that claims an earlier read only makes its own
// contribution look older.
func readTimestamp(observed, cycleTs, roundTs uint64) uint64 {
	if observed == 0 {
		return cycleTs
	}
	return min(observed, roundTs)
}

// leaveOutLagging clears keep for the fresh contributions whose cycle started
// more than one and a half roundIntervals before the minContributions-th
// freshest one. It returns how many it cleared, and leaves everything in when
// fresh cannot exceed minContributions or the interval is unknown. fresh lists
// indexes into contributions and is reordered, freshest first. ts holds the
// agreed timestamp of each fresh contribution's cycle start.
func leaveOutLagging(contributions []streamContribution, fresh []int, ts []uint64, keep []bool, roundInterval time.Duration, minContributions int) int {
	if roundInterval <= 0 || minContributions <= 0 || len(fresh) <= minContributions {
		return 0
	}
	slices.SortStableFunc(fresh, func(x, y int) int {
		return cmp.Or(cmp.Compare(ts[y], ts[x]), cmp.Compare(contributions[y].cycleStartSeqNr, contributions[x].cycleStartSeqNr))
	})
	pivot := fresh[minContributions-1]
	// One round behind often exceeds the median interval, so allow 1.5.
	slack := uint64(roundInterval) * 3 / 2 //nolint:gosec // G115 positive duration
	lagging := 0
	for _, i := range fresh[minContributions:] {
		if ts[i]+slack < ts[pivot] {
			keep[i] = false
			lagging++
		}
	}
	return lagging
}

// Freshness metrics. Node-local observations with no effect on consensus.
var (
	freshnessStaleContributionsMetric = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "freshness",
		Name:      "stale_contributions_total",
		Help:      "Stream value contributions judged stale by the state transition.",
	}, []string{"donID", "reason"})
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
		Help:      "Round interval estimated from the agreed timestamps of recent rounds, as used for the stream value age limit.",
	}, []string{"donID"})
)

// freshnessMetrics holds the label children for one DON, resolved once at
// plugin construction so the state transition does no label lookup per round.
type freshnessMetrics struct {
	staleByRounds, staleByTime, lagging prometheus.Counter
	roundInterval                       prometheus.Gauge
}

func newFreshnessMetrics(donID uint32) *freshnessMetrics {
	don := strconv.FormatUint(uint64(donID), 10)
	return &freshnessMetrics{
		staleByRounds: freshnessStaleContributionsMetric.WithLabelValues(don, "rounds"),
		staleByTime:   freshnessStaleContributionsMetric.WithLabelValues(don, "time"),
		lagging:       freshnessLaggingContributionsMetric.WithLabelValues(don),
		roundInterval: freshnessRoundIntervalMetric.WithLabelValues(don),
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
	if s.contributionsLagging > 0 {
		m.lagging.Add(float64(s.contributionsLagging))
	}
	m.roundInterval.Set(s.roundInterval.Seconds())
}
