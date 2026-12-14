package llo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"

	"github.com/smartcontractkit/chainlink-data-streams/llo/dev/v31/llotest"
	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
)

func testPump(t *testing.T, ds DataSource, bbf ocr3_1types.BlobBroadcastFetcher) *blobPump {
	t.Helper()
	p := newBlobPump(logger.Test(t), blobPumpParams{
		bbf:                bbf,
		ds:                 ds,
		configDigest:       ocrtypes.ConfigDigest{1},
		verboseLogging:     true,
		observationTimeout: tests.WaitTimeout(t),
		broadcastTimeout:   tests.WaitTimeout(t),
	})
	p.Start()
	t.Cleanup(func() { assert.True(t, p.Close(), "pump did not stop cleanly") })
	return p
}

func pumpInputFor(seqNr uint64) pumpInput {
	return pumpInput{streams: []llotypes.StreamID{100}, seqNr: seqNr, lifeCycleStage: protocol.LifeCycleStageProduction}
}

func mockDS() *mockDataSource {
	return &mockDataSource{vals: protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(7))}}
}

// Test_blobPump_TakeKicksNextCycle covers the cadence contract: the first Take
// finds nothing and kicks a cycle, and the snapshot it produces is served to the
// next Take.
func Test_blobPump_TakeKicksNextCycle(t *testing.T) {
	ds := mockDS()
	bc := newFakeBroadcaster()
	p := testPump(t, ds, bc)

	before := uint64(time.Now().UnixNano()) //nolint:gosec // G115 positive since 1970
	p.SetInput(pumpInputFor(2))
	snap, reason := p.Take(2)
	require.Nil(t, snap)
	require.NotEmpty(t, reason)

	require.Eventually(t, func() bool { return p.Cycles() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)

	p.SetInput(pumpInputFor(3))
	snap, reason = p.Take(3)
	after := uint64(time.Now().UnixNano()) //nolint:gosec // G115 positive since 1970
	require.NotNil(t, snap, "reason: %s", reason)
	require.Equal(t, uint64(2), snap.cycleStartSeqNr)
	require.NotEmpty(t, snap.blobHandleBytes)
	require.Equal(t, uint64(1), p.Misses())

	// The blob was hinted to expire a fetch margin past the reuse horizon. Assert on the first
	// broadcast, the one the snapshot came from. Later cycles may have
	// broadcast since.
	hints := bc.Hints()
	require.NotEmpty(t, hints)
	require.Equal(t, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: 2 + MaxStreamValueAgeRounds + blobFetchMarginRounds}, hints[0])

	// The snapshot's handle fetches back the payload the pump broadcast.
	var handle ocr3_1types.BlobHandle
	require.NoError(t, handle.UnmarshalBinary(snap.blobHandleBytes))
	payload, err := bc.FetchBlob(tests.Context(t), handle)
	require.NoError(t, err)
	require.NotEmpty(t, payload)

	// The payload carries the cycle start and the time Observe returned.
	raw, err := decodeBlobPayload(payload, maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)
	chunk := &protocol.LLOBlobPayloadProto{}
	require.NoError(t, proto.Unmarshal(raw, chunk))
	require.EqualValues(t, 2, chunk.CycleStartSeqNr)
	require.GreaterOrEqual(t, chunk.ObservedTimestampNanoseconds, before)
	require.LessOrEqual(t, chunk.ObservedTimestampNanoseconds, after)

	// Taking a snapshot also kicks, so the pump keeps running.
	require.Eventually(t, func() bool { return p.Cycles() >= 2 }, tests.WaitTimeout(t), 10*time.Millisecond)
}

func Test_blobPump_DropsUnrequestedStreams(t *testing.T) {
	ds := mockDS()
	ds.vals[999] = protocol.ToDecimal(decimal.NewFromInt(9))
	p := testPump(t, ds, newFakeBroadcaster())

	p.SetInput(pumpInputFor(2))
	p.Take(2)
	require.Eventually(t, func() bool { return p.Cycles() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)

	p.SetInput(pumpInputFor(3))
	snap, reason := p.Take(3)
	require.NotNil(t, snap, "reason: %s", reason)
	require.Equal(t, 1, snap.requestedStreams)
	require.Equal(t, 1, snap.observedStreams)
}

func Test_dropUnobservable(t *testing.T) {
	over := new(big.Int).Lsh(big.NewInt(1), protocol.MaxDecimalCoefficientBits+1)
	sv := protocol.StreamValues{
		1: protocol.ToDecimal(decimal.NewFromInt(7)),
		2: protocol.ToDecimal(decimal.NewFromBigInt(over, 0)),
		3: nil,
	}
	dropUnobservable(sv, logger.Test(t), 1)
	assert.Equal(t, protocol.ToDecimal(decimal.NewFromInt(7)), sv[1])
	assert.Nil(t, sv[2])
	assert.Nil(t, sv[3])

	// What is left decodes on the receiving side.
	payload, err := marshalStreamValues(sv, 1, 0)
	require.NoError(t, err)
	raw, err := decodeBlobPayload(payload, maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)
	chunk := &protocol.LLOBlobPayloadProto{}
	require.NoError(t, proto.Unmarshal(raw, chunk))
	require.Len(t, chunk.StreamValues, 1)
	_, err = streamValueFromProtoAllowNil(chunk.StreamValues[1])
	require.NoError(t, err)
}

// referenceCheckObservable is checkObservable without the decimal shortcut. It
// round trips through the receiver's decode.
func referenceCheckObservable(v protocol.StreamValue) error {
	pb, err := protocol.StreamValueToProto(v)
	if err == nil {
		_, err = streamValueFromProtoAllowNil(pb)
	}
	return err
}

func observableCases() []protocol.StreamValue {
	limit := new(big.Int).Lsh(big.NewInt(1), protocol.MaxDecimalCoefficientBits)
	over := new(big.Int).Lsh(big.NewInt(1), protocol.MaxDecimalCoefficientBits+1)
	coefs := []*big.Int{big.NewInt(0), big.NewInt(-7), new(big.Int).Sub(limit, big.NewInt(1)), new(big.Int).Neg(new(big.Int).Sub(limit, big.NewInt(1))), limit, over, new(big.Int).Neg(over)}
	exps := []int32{0, -18, protocol.MaxDecimalExponent, -protocol.MaxDecimalExponent, protocol.MaxDecimalExponent + 1, -protocol.MaxDecimalExponent - 1, math.MinInt32}
	var cases []protocol.StreamValue
	for _, c := range coefs {
		for _, e := range exps {
			d := decimal.NewFromBigInt(c, e)
			cases = append(cases,
				protocol.ToDecimal(d),
				&protocol.Quote{Bid: d, Benchmark: decimal.NewFromInt(1), Ask: d},
				&protocol.TimestampedStreamValue{ObservedAtNanoseconds: 1, StreamValue: protocol.ToDecimal(d)})
		}
	}
	return append(cases,
		(*protocol.Decimal)(nil),
		protocol.ToDecimal(decimal.Decimal{}),
		&protocol.TimestampedStreamValue{StreamValue: &protocol.Quote{}},
		(*protocol.Quote)(nil))
}

func Test_checkObservable_MatchesDecode(t *testing.T) {
	for i, v := range observableCases() {
		require.Equal(t, fmt.Sprint(referenceCheckObservable(v)), fmt.Sprint(checkObservable(v)), "case %d: %v", i, v)
	}
}

func FuzzCheckObservable(f *testing.F) {
	f.Add([]byte{1}, int32(0), false)
	f.Add(bytes.Repeat([]byte{0xff}, 25), int32(1001), true)
	f.Add(bytes.Repeat([]byte{0xff}, 25), int32(0), false)
	f.Fuzz(func(t *testing.T, mag []byte, exp int32, neg bool) {
		c := new(big.Int).SetBytes(mag)
		if neg {
			c.Neg(c)
		}
		v := protocol.ToDecimal(decimal.NewFromBigInt(c, exp))
		require.Equal(t, fmt.Sprint(referenceCheckObservable(v)), fmt.Sprint(checkObservable(v)))
	})
}

// Test_blobPump_ReusesSnapshotUntilNewerParks covers reuse: the parked
// snapshot serves every round until a newer one replaces it, taken or not. The
// data source never returns, so only the snapshots parked by hand are offered.
func Test_blobPump_ReusesSnapshotUntilNewerParks(t *testing.T) {
	ds := &gatedDataSource{release: make(chan struct{}), entered: make(chan struct{})}
	defer close(ds.release)
	p := testPump(t, ds, newFakeBroadcaster())
	p.SetInput(pumpInputFor(2))

	first := &blobSnapshot{blobHandleBytes: []byte{1}, cycleStartSeqNr: 2}
	p.park(first)
	for seqNr := uint64(3); seqNr <= 2+MaxStreamValueAgeRounds; seqNr++ {
		snap, reason := p.Take(seqNr)
		require.Same(t, first, snap, "seqNr %d: %s", seqNr, reason)
	}
	require.Equal(t, uint64(MaxStreamValueAgeRounds-1), p.Reuses())
	require.Zero(t, p.Misses())

	// Past the reuse horizon the old snapshot is withheld, not replaced.
	snap, reason := p.Take(3 + MaxStreamValueAgeRounds)
	require.Nil(t, snap)
	require.Contains(t, reason, "past the reuse horizon")
	require.Equal(t, uint64(1), p.Misses())

	// A newer snapshot replaces the previous one whether or not it was taken.
	second := &blobSnapshot{blobHandleBytes: []byte{2}, cycleStartSeqNr: 6}
	p.park(second)
	third := &blobSnapshot{blobHandleBytes: []byte{3}, cycleStartSeqNr: 7}
	p.park(third)
	snap, reason = p.Take(8)
	require.Same(t, third, snap, reason)
	require.Equal(t, uint64(MaxStreamValueAgeRounds-1), p.Reuses(), "first take of a new snapshot is not a reuse")
}

func Test_blobPump_OffersSnapshotWithinReuseHorizon(t *testing.T) {
	// The only local gate. The blob expires at the end of the horizon, and
	// freshness is the state transition's call.
	park := func(p *blobPump) {
		p.park(&blobSnapshot{blobHandleBytes: []byte{1}, cycleStartSeqNr: 2})
	}

	t.Run("offered up to the horizon", func(t *testing.T) {
		p := testPump(t, mockDS(), newFakeBroadcaster())
		for seqNr := uint64(3); seqNr <= 2+MaxStreamValueAgeRounds; seqNr++ {
			park(p)
			snap, reason := p.Take(seqNr)
			require.NotNil(t, snap, "seqNr %d: %s", seqNr, reason)
		}
		require.Zero(t, p.Misses())
	})

	t.Run("withheld past the horizon", func(t *testing.T) {
		p := testPump(t, mockDS(), newFakeBroadcaster())
		park(p)
		snap, reason := p.Take(3 + MaxStreamValueAgeRounds)
		require.Nil(t, snap)
		require.Contains(t, reason, "past the reuse horizon")
		require.Equal(t, uint64(1), p.Misses())
	})
}

// Test_blobPump_TakeDoesNotWaitForInFlightCycle asserts Observation never
// blocks on the pump: with a cycle in flight, Take reuses what is parked, or
// misses when nothing is.
func Test_blobPump_TakeDoesNotWaitForInFlightCycle(t *testing.T) {
	ds := &gatedDataSource{release: make(chan struct{}), entered: make(chan struct{})}
	defer close(ds.release)
	p := testPump(t, ds, newFakeBroadcaster())
	p.SetInput(pumpInputFor(2))

	snap, reason := p.Take(2)
	require.Nil(t, snap)
	require.Equal(t, "no snapshot parked", reason)
	select {
	case <-ds.entered:
	case <-time.After(tests.WaitTimeout(t)):
		t.Fatal("DataSource.Observe was never called")
	}

	snap, reason = p.Take(2)
	require.Nil(t, snap)
	require.Equal(t, "cycle in flight", reason)

	old := &blobSnapshot{blobHandleBytes: []byte{1}, cycleStartSeqNr: 2}
	p.park(old)
	snap, _ = p.Take(3)
	require.Same(t, old, snap)
	snap, reason = p.Take(4)
	require.Same(t, old, snap, reason)
	require.Equal(t, uint64(1), p.Reuses())
}

// Test_blobPump_ParksNothingOnFailure covers both failure modes: a data-source
// error and a broadcast error. Neither may park a snapshot, since stream values
// are only ever disseminated by blob.
func Test_blobPump_ParksNothingOnFailure(t *testing.T) {
	t.Run("data source error", func(t *testing.T) {
		ds := mockDS()
		ds.err = errors.New("bridge down")
		p := testPump(t, ds, newFakeBroadcaster())
		p.SetInput(pumpInputFor(2))
		_, _ = p.Take(2)

		require.Eventually(t, func() bool { return ds.observeCount() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
		require.Zero(t, p.Cycles())
		snap, _ := p.Take(3)
		require.Nil(t, snap)
	})

	t.Run("broadcast error", func(t *testing.T) {
		bc := func() *llotest.BlobBroadcastFetcher {
			bc := newFakeBroadcaster()
			bc.SetBroadcastError(errors.New("broadcast unavailable"))
			return bc
		}()
		p := testPump(t, mockDS(), bc)
		p.SetInput(pumpInputFor(2))
		_, _ = p.Take(2)

		require.Eventually(t, func() bool { return bc.Broadcasts() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
		require.Zero(t, p.Cycles())
		snap, _ := p.Take(3)
		require.Nil(t, snap)
	})
}

// Test_blobPump_SkipsIdleInput asserts the pump does not observe (or spend blob
// budget) when there is nothing to observe.
func Test_blobPump_SkipsIdleInput(t *testing.T) {
	for name, in := range map[string]pumpInput{
		"no input yet": {},
		"no streams":   {seqNr: 2, lifeCycleStage: protocol.LifeCycleStageProduction},
		"retired":      {streams: []llotypes.StreamID{100}, seqNr: 2, lifeCycleStage: protocol.LifeCycleStageRetired},
	} {
		t.Run(name, func(t *testing.T) {
			ds := mockDS()
			bc := newFakeBroadcaster()
			p := testPump(t, ds, bc)
			p.SetInput(in)
			for i := 0; i < 3; i++ {
				_, _ = p.Take(2)
			}
			// Give the loop a chance to run the kicked cycles.
			require.Never(t, func() bool { return ds.observeCount() > 0 || bc.Broadcasts() > 0 }, 100*time.Millisecond, 10*time.Millisecond)
			require.Zero(t, p.Cycles())
		})
	}
}

// Test_blobPump_SingleFlight asserts cycles are serial: however many kicks
// arrive, only one DataSource.Observe runs at a time.
func Test_blobPump_SingleFlight(t *testing.T) {
	release := make(chan struct{})
	ds := &blockingDataSource{release: release}
	p := testPump(t, ds, newFakeBroadcaster())
	p.SetInput(pumpInputFor(2))

	for i := 0; i < 10; i++ {
		_, _ = p.Take(2)
	}
	require.Eventually(t, func() bool { return ds.started() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
	require.Never(t, func() bool { return ds.concurrent() > 1 }, 100*time.Millisecond, 10*time.Millisecond)
	close(release)
}

// gatedDataSource blocks until released and then observes normally, modelling a
// cycle that is still gathering values when Take arrives.
type gatedDataSource struct {
	release chan struct{}
	entered chan struct{}
	once    sync.Once
	// err, when set, fails the observation instead of producing values, so the
	// cycle unwinds without parking anything.
	err error
}

func (g *gatedDataSource) Observe(ctx context.Context, sv protocol.StreamValues, opts DSOpts) error {
	g.once.Do(func() { close(g.entered) })
	select {
	case <-g.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	if g.err != nil {
		return g.err
	}
	sv[100] = protocol.ToDecimal(decimal.NewFromInt(7))
	return nil
}

// Test_blobPump_RoundPeriodOnlyMeasuresConsecutiveRounds pins the cadence
// estimate to gaps that really are one round wide: rounds that observe no
// streams skip Take, and folding the wider gap they leave would inflate the
// derived age bound.
// Test_blobPump_ExpectedMissesAreNotCounted covers the rounds that lose their
// stream values by design: a pump with no transport wired, and a round whose
// input gives a cycle nothing to do. Neither is a miss, so the counters stay
// clean and the streak error stays reserved for a pump that should be
// producing and is not.
func Test_blobPump_ExpectedMissesAreNotCounted(t *testing.T) {
	t.Run("disabled pump", func(t *testing.T) {
		p := testPump(t, nil, nil)

		for i := 0; i < 2*missStreakLogThreshold; i++ {
			snap, reason := p.Take(2)
			require.Nil(t, snap)
			require.Equal(t, "blob pump disabled", reason)
		}
		require.Zero(t, p.Misses())
		require.Zero(t, p.missStreak.Load())
	})

	t.Run("nothing to observe", func(t *testing.T) {
		p := testPump(t, mockDS(), newFakeBroadcaster())
		p.SetInput(pumpInput{streams: nil, seqNr: 2, lifeCycleStage: protocol.LifeCycleStageProduction})

		snap, reason := p.Take(2)
		require.Nil(t, snap)
		require.Equal(t, "nothing to observe this round", reason)
		require.Zero(t, p.Misses())
		require.Zero(t, p.missStreak.Load())
	})

	t.Run("retired", func(t *testing.T) {
		p := testPump(t, mockDS(), newFakeBroadcaster())
		p.SetInput(pumpInput{streams: []llotypes.StreamID{100}, seqNr: 2, lifeCycleStage: protocol.LifeCycleStageRetired})

		snap, reason := p.Take(2)
		require.Nil(t, snap)
		require.Equal(t, "nothing to observe this round", reason)
		require.Zero(t, p.Misses())
		require.Zero(t, p.missStreak.Load())
	})
}

func Test_observableStreams(t *testing.T) {
	state := &kvState{channelDefinitions: llotypes.ChannelDefinitions{
		1: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{
			{StreamID: 100, Aggregator: llotypes.AggregatorMedian},
			{StreamID: 101, Aggregator: llotypes.AggregatorCalculated},
		}},
		// Duplicate stream across channels must be listed once.
		2: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}},
		3: {ReportFormat: llotypes.ReportFormatJSON, Tombstone: true, Streams: []llotypes.Stream{{StreamID: 102, Aggregator: llotypes.AggregatorMedian}}},
		// Backfill reports are built from the channel opts, so its streams are
		// not observed. Here the target (3) is tombstoned, which is the case
		// where the backfill channel would otherwise keep 102 observed.
		4: {ReportFormat: llotypes.ReportFormatHistoryBackfill, Streams: []llotypes.Stream{{StreamID: 102, Aggregator: llotypes.AggregatorMedian}}},
	}}
	require.ElementsMatch(t, []llotypes.StreamID{100}, observableStreams(state))
	require.Empty(t, observableStreams(&kvState{}))
}

// Test_blobPump_DisabledIsInert covers hosts that run the plugin without blob
// transport (a nil BlobBroadcastFetcher, as some harnesses pass): the pump must
// stay inert instead of dereferencing the nil dependency in its loop goroutine.
func Test_blobPump_DisabledIsInert(t *testing.T) {
	t.Run("nil broadcaster", func(t *testing.T) {
		ds := mockDS()
		p := testPump(t, ds, nil)
		p.SetInput(pumpInputFor(2))
		for i := 0; i < 3; i++ {
			snap, reason := p.Take(2)
			require.Nil(t, snap)
			require.Equal(t, "blob pump disabled", reason)
		}
		require.Never(t, func() bool { return ds.observeCount() > 0 }, 100*time.Millisecond, 10*time.Millisecond)
		require.Zero(t, p.Cycles())
	})

	t.Run("nil data source", func(t *testing.T) {
		bc := newFakeBroadcaster()
		p := testPump(t, nil, bc)
		p.SetInput(pumpInputFor(2))
		snap, reason := p.Take(2)
		require.Nil(t, snap)
		require.Equal(t, "blob pump disabled", reason)
		require.Zero(t, bc.Broadcasts())
	})
}

type panicDataSource struct{ calls atomic.Int64 }

func (p *panicDataSource) Observe(ctx context.Context, sv protocol.StreamValues, opts DSOpts) error {
	p.calls.Add(1)
	panic("malformed observation input")
}

// Test_blobPump_SurvivesDataSourcePanic asserts a panicking DataSource does not
// take down the pump goroutine (and with it the process); the cycle simply parks
// nothing and later cycles still run.
func Test_blobPump_SurvivesDataSourcePanic(t *testing.T) {
	ds := &panicDataSource{}
	p := testPump(t, ds, newFakeBroadcaster())

	p.SetInput(pumpInputFor(2))
	_, _ = p.Take(2)
	require.Eventually(t, func() bool { return ds.calls.Load() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
	require.Zero(t, p.Cycles())

	// Pump goroutine is still alive: a second kick still reaches the DataSource.
	p.SetInput(pumpInputFor(3))
	_, _ = p.Take(3)
	require.Eventually(t, func() bool { return ds.calls.Load() >= 2 }, tests.WaitTimeout(t), 10*time.Millisecond)
	// Take kicks before it returns, so the last kicked cycle may still be
	// running; it must unwind rather than leave the flag stuck.
	require.Eventually(t, func() bool { return !p.inFlight.Load() }, tests.WaitTimeout(t), 10*time.Millisecond)
}

// stuckDataSource ignores its context and blocks until released, modelling a
// host DataSource that does not honor cancellation.
type stuckDataSource struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *stuckDataSource) Observe(ctx context.Context, sv protocol.StreamValues, opts DSOpts) error {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return errors.New("released")
}

// Test_blobPump_CloseDoesNotHangOnStuckDataSource asserts Close gives up after
// closeTimeout rather than waiting forever on a DataSource that ignores its
// context. The DataSource is shared between the blue and green instances, so a
// Close that never returns would also keep the other instance and the source
// itself from closing.
func Test_blobPump_CloseDoesNotHangOnStuckDataSource(t *testing.T) {
	ds := &stuckDataSource{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(ds.release)

	p := newBlobPump(logger.Test(t), blobPumpParams{
		bbf:                newFakeBroadcaster(),
		ds:                 ds,
		observationTimeout: time.Minute,
		broadcastTimeout:   time.Second,
	})
	require.Equal(t, pumpCloseTimeout, p.closeTimeout, "closeTimeout must not derive from the cycle timeouts")
	p.closeTimeout = 100 * time.Millisecond
	p.Start()

	p.SetInput(pumpInputFor(2))
	p.Take(2)
	select {
	case <-ds.entered:
	case <-time.After(tests.WaitTimeout(t)):
		t.Fatal("DataSource.Observe was never called")
	}

	done := make(chan bool, 1)
	go func() { done <- p.Close() }()
	select {
	case ok := <-done:
		require.False(t, ok, "Close must report the cycle did not unwind")
	case <-time.After(tests.WaitTimeout(t)):
		t.Fatal("Close hung on a DataSource that ignores context")
	}
}

// flakyBroadcaster fails the first failures broadcasts and then delegates.
type flakyBroadcaster struct {
	*llotest.BlobBroadcastFetcher
	failures atomic.Int64
	attempts atomic.Int64
}

func (f *flakyBroadcaster) BroadcastBlob(ctx context.Context, payload []byte, hint ocr3_1types.BlobExpirationHint) (ocr3_1types.BlobHandle, error) {
	f.attempts.Add(1)
	if f.failures.Add(-1) >= 0 {
		return ocr3_1types.BlobHandle{}, errors.New("broadcast unavailable")
	}
	return f.BlobBroadcastFetcher.BroadcastBlob(ctx, payload, hint)
}

// Test_blobPump_DoesNotRetryFailedBroadcast asserts a failed broadcast ends
// the cycle with nothing parked, and the next round's kick reads fresh values
// instead of resending the old ones.
func Test_blobPump_DoesNotRetryFailedBroadcast(t *testing.T) {
	ds := mockDS()
	bc := &flakyBroadcaster{BlobBroadcastFetcher: newFakeBroadcaster()}
	bc.failures.Store(1)

	p := testPump(t, ds, bc)
	p.SetInput(pumpInputFor(2))
	_, _ = p.Take(2)

	require.Eventually(t, func() bool { return bc.attempts.Load() == 1 && !p.inFlight.Load() }, tests.WaitTimeout(t), 10*time.Millisecond)
	require.Zero(t, p.Cycles())

	p.SetInput(pumpInputFor(3))
	snap, _ := p.Take(3)
	require.Nil(t, snap)

	require.Eventually(t, func() bool { return p.Cycles() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
	require.EqualValues(t, 2, bc.attempts.Load())
	snap, reason := p.Take(4)
	require.NotNil(t, snap, reason)
	require.EqualValues(t, 3, snap.cycleStartSeqNr, "the next cycle gathered fresh values")
}

// advancingDataSource publishes a later round to the pump while it observes, as
// rounds do when DataSource.Observe is slow.
type advancingDataSource struct {
	*mockDataSource
	advance func()
}

func (a *advancingDataSource) Observe(ctx context.Context, sv protocol.StreamValues, opts DSOpts) error {
	a.advance()
	return a.mockDataSource.Observe(ctx, sv, opts)
}

// Test_blobPump_SkipsBroadcastPastReuseHorizon asserts a cycle that reaches
// the broadcast after the last round that could reference its values
// broadcasts nothing, and one that reaches it in time hints the blob to expire
// at the end of the horizon.
func Test_blobPump_SkipsBroadcastPastReuseHorizon(t *testing.T) {
	run := func(t *testing.T, advanceTo uint64) (*blobPump, *llotest.BlobBroadcastFetcher) {
		inner := newFakeBroadcaster()
		var p *blobPump
		ds := &advancingDataSource{mockDataSource: mockDS(), advance: func() { p.SetInput(pumpInputFor(advanceTo)) }}
		p = testPump(t, ds, inner)
		p.SetInput(pumpInputFor(2))
		_, _ = p.Take(2)
		require.Eventually(t, func() bool { return !p.inFlight.Load() && ds.observeCount() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
		return p, inner
	}

	t.Run("within the horizon", func(t *testing.T) {
		p, inner := run(t, 1+MaxStreamValueAgeRounds)
		require.Eventually(t, func() bool { return p.Cycles() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
		hints := inner.Hints()
		require.NotEmpty(t, hints)
		require.Equal(t, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: 2 + MaxStreamValueAgeRounds + blobFetchMarginRounds}, hints[0])
	})

	t.Run("past the horizon", func(t *testing.T) {
		p, inner := run(t, 2+MaxStreamValueAgeRounds)
		require.Zero(t, p.Cycles())
		require.Empty(t, inner.Hints())
	})
}

// stuckBroadcaster blocks every broadcast until its context is done, as a
// broadcast that cannot collect a quorum does.
type stuckBroadcaster struct {
	*llotest.BlobBroadcastFetcher
	entered chan struct{}
	cause   chan error
}

func (b *stuckBroadcaster) BroadcastBlob(ctx context.Context, _ []byte, _ ocr3_1types.BlobExpirationHint) (ocr3_1types.BlobHandle, error) {
	close(b.entered)
	<-ctx.Done()
	b.cause <- context.Cause(ctx)
	return ocr3_1types.BlobHandle{}, ctx.Err()
}

// Test_blobPump_CancelsBroadcastPastReuseHorizon asserts a broadcast still in
// progress when the rounds move past its values' reuse horizon is cancelled,
// rather than holding the pump until the broadcast deadline.
func Test_blobPump_CancelsBroadcastPastReuseHorizon(t *testing.T) {
	bc := &stuckBroadcaster{BlobBroadcastFetcher: newFakeBroadcaster(), entered: make(chan struct{}), cause: make(chan error, 1)}
	p := testPump(t, mockDS(), bc)
	p.broadcastTimeout = time.Hour
	p.SetInput(pumpInputFor(2))
	_, _ = p.Take(2)

	select {
	case <-bc.entered:
	case <-time.After(tests.WaitTimeout(t)):
		t.Fatal("BroadcastBlob was never called")
	}

	// A snapshot parked now could still be taken at the last round of the
	// horizon: the broadcast keeps going.
	p.SetInput(pumpInputFor(1 + MaxStreamValueAgeRounds))
	select {
	case err := <-bc.cause:
		t.Fatalf("broadcast cancelled within the horizon: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// The last round of the horizon has started, so a snapshot parked now could
	// only be taken after it.
	p.SetInput(pumpInputFor(2 + MaxStreamValueAgeRounds))
	select {
	case err := <-bc.cause:
		require.ErrorIs(t, err, errPastReuseHorizon)
	case <-time.After(tests.WaitTimeout(t)):
		t.Fatal("broadcast was not cancelled past the horizon")
	}
	require.Eventually(t, func() bool { return !p.inFlight.Load() }, tests.WaitTimeout(t), 10*time.Millisecond)
	require.Zero(t, p.Cycles())
}

// slowDataSource spends its whole deadline before returning values, as the
// chainlink data source can on its first call.
type slowDataSource struct{ vals protocol.StreamValues }

func (s *slowDataSource) Observe(ctx context.Context, sv protocol.StreamValues, opts DSOpts) error {
	<-ctx.Done()
	for id := range sv {
		sv[id] = s.vals[id]
	}
	return nil
}

// deadlineBroadcaster fails a broadcast whose context is already done, as the
// libocr blob endpoint does.
type deadlineBroadcaster struct {
	*llotest.BlobBroadcastFetcher
}

func (d deadlineBroadcaster) BroadcastBlob(ctx context.Context, payload []byte, hint ocr3_1types.BlobExpirationHint) (ocr3_1types.BlobHandle, error) {
	if err := ctx.Err(); err != nil {
		return ocr3_1types.BlobHandle{}, err
	}
	return d.BlobBroadcastFetcher.BroadcastBlob(ctx, payload, hint)
}

// Test_blobPump_BroadcastHasItsOwnDeadline asserts a DataSource that uses its
// whole observation timeout does not leave the broadcast with an expired
// context.
func Test_blobPump_BroadcastHasItsOwnDeadline(t *testing.T) {
	ds := &slowDataSource{vals: protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(7))}}
	bc := deadlineBroadcaster{newFakeBroadcaster()}

	p := newBlobPump(logger.Test(t), blobPumpParams{
		bbf:                bc,
		ds:                 ds,
		observationTimeout: 20 * time.Millisecond,
		broadcastTimeout:   tests.WaitTimeout(t),
	})
	p.Start()
	t.Cleanup(func() { assert.True(t, p.Close(), "pump did not stop cleanly") })

	p.SetInput(pumpInputFor(2))
	_, _ = p.Take(2)

	require.Eventually(t, func() bool { return p.Cycles() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
	snap, reason := p.Take(3)
	require.NotNil(t, snap, reason)
}
