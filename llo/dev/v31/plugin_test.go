package llo

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"

	"github.com/smartcontractkit/chainlink-data-streams/llo/dev/v31/llotest"
	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol/calculated"
	"github.com/smartcontractkit/chainlink-data-streams/llo/reportcodec"

	"github.com/smartcontractkit/libocr/commontypes"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	"google.golang.org/protobuf/proto"
)

// --- test doubles ---

// memKV is an in-memory KeyValueStateReadWriter.
type memKV struct {
	m     map[string][]byte
	reads map[string]int
}

func newMemKV() *memKV { return &memKV{m: map[string][]byte{}, reads: map[string]int{}} }

func (k *memKV) Read(key []byte) ([]byte, error) {
	k.reads[string(key)]++
	v, ok := k.m[string(key)]
	if !ok {
		return nil, nil
	}
	return append([]byte{}, v...), nil
}
func (k *memKV) Write(key, value []byte) error {
	k.m[string(key)] = append([]byte{}, value...)
	return nil
}
func (k *memKV) Delete(key []byte) error {
	delete(k.m, string(key))
	return nil
}

var _ ocr3_1types.KeyValueStateReadWriter = &memKV{}

// readCount counts Read calls per key, for cache assertions.
func (k *memKV) readCount(key []byte) int { return k.reads[string(key)] }

// --- KV record accessors for assertions ---

// kvChannelDefs decodes the c/defs record.
func kvChannelDefs(t *testing.T, kv *memKV) llotypes.ChannelDefinitions {
	t.Helper()
	defs, err := readChannelState(kv)
	require.NoError(t, err)
	return defs
}

// kvHotState decodes the r/agg record into a kvState projection.
func kvHotState(t *testing.T, kv *memKV) *kvState {
	t.Helper()
	s := &kvState{
		validAfterNanoseconds: map[llotypes.ChannelID]uint64{},
		reportedLastRound:     map[llotypes.ChannelID]bool{},
		carryForward:          map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{},
	}
	require.NoError(t, readHotState(kv, s, logger.Test(t)))
	return s
}

// errBroadcaster is a BlobBroadcastFetcher whose BroadcastBlob always fails.
// (A real BlobHandle cannot be constructed outside libocr, so the blob success
// path is exercised only in integration tests with libocr-provided doubles.)
type errBroadcaster struct{ broadcastCalled bool }

func (b *errBroadcaster) BroadcastBlob(context.Context, []byte, ocr3_1types.BlobExpirationHint) (ocr3_1types.BlobHandle, error) {
	b.broadcastCalled = true
	return ocr3_1types.BlobHandle{}, errors.New("broadcast unavailable")
}
func (b *errBroadcaster) FetchBlob(context.Context, ocr3_1types.BlobHandle) ([]byte, error) {
	return nil, errors.New("no blobs")
}

var _ ocr3_1types.BlobBroadcastFetcher = &errBroadcaster{}

// The blob-carrying paths use the exported in-memory double from llotest, which
// is also what non-libocr hosts (benchmarks, simulation harnesses) should pass
// to NewReportingPlugin in place of a nil BlobBroadcastFetcher.
func newFakeBroadcaster() *llotest.BlobBroadcastFetcher { return llotest.NewBlobBroadcastFetcher() }

// --- helpers ---

func testPlugin(t *testing.T) *Plugin {
	return &Plugin{
		BlobPayloads:                        newBlobPayloadCache(),
		Config:                              Config{VerboseLogging: true},
		ConfigDigest:                        ocrtypes.ConfigDigest{1, 2, 3},
		Logger:                              logger.Test(t),
		N:                                   4,
		F:                                   1,
		ReportCodecs:                        map[llotypes.ReportFormat]protocol.ReportCodec{llotypes.ReportFormatJSON: reportcodec.JSONReportCodec{}},
		ChannelCache:                        protocol.NewChannelCache(),
		ProtocolVersion:                     0,
		DefaultMinReportIntervalNanoseconds: 0,
		// Floor of 3 contributions, which is what N=4, F=1 can sustain.
		AggregationFaultTolerance: 1,
	}
}

// attachPump wires a plugin to a data source and broadcaster through a blob pump
// with test-friendly timings, and stops it at the end of the test.
func attachPump(t *testing.T, p *Plugin, ds DataSource, bbf ocr3_1types.BlobBroadcastFetcher) *blobPump {
	t.Helper()
	p.DataSource = ds
	p.pump = newBlobPump(logger.Test(t), blobPumpParams{
		bbf:                bbf,
		ds:                 ds,
		configDigest:       p.ConfigDigest,
		verboseLogging:     true,
		observationTimeout: tests.WaitTimeout(t),
		broadcastTimeout:   tests.WaitTimeout(t),
	})
	p.pump.Start()
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	return p.pump
}

func ao(observer int, obsBytes []byte) ocrtypes.AttributedObservation {
	return ocrtypes.AttributedObservation{Observer: commontypes.OracleID(observer), Observation: obsBytes}
}

// emptyRound is a quorum of empty observations, the only kind round 1 accepts.
func emptyRound() []ocrtypes.AttributedObservation {
	return []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil), ao(3, nil)}
}

// testSupportedReportFormats is the codec coverage a fixture oracle advertises
// by default: every format the tests in this package build channels for.
var testSupportedReportFormats = formatSet(
	llotypes.ReportFormatJSON,
	llotypes.ReportFormatEVMPremiumLegacy,
	llotypes.ReportFormatEVMABIEncodeUnpacked,
	llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
	llotypes.ReportFormatHistoryBackfill,
)

// formatSet builds the advertised-format set a fixture oracle carries.
func formatSet(formats ...llotypes.ReportFormat) map[llotypes.ReportFormat]struct{} {
	out := make(map[llotypes.ReportFormat]struct{}, len(formats))
	for _, f := range formats {
		out[f] = struct{}{}
	}
	return out
}

// testBlobs is the shared in-memory blob store used by StateTransition
// fixtures. It is content-addressed and mutex-guarded, so tests can share it.
var testBlobs = llotest.NewBlobBroadcastFetcher()

// mustEncodeObs encodes an observation for use as a StateTransition fixture.
// Stream values travel the production path: broadcast into testBlobs and
// referenced by handle. Pass testBlobs as the fetcher to StateTransition.
func mustEncodeObs(t *testing.T, obs Observation) []byte {
	t.Helper()
	// A real oracle always advertises the formats it can encode, and channel
	// reportability requires 2f+1 of them to do so. Fixtures that do not care
	// about the support gate get the full set, so they behave like a healthy
	// DON; tests that exercise the gate set the field explicitly.
	if obs.SupportedReportFormats == nil {
		obs.SupportedReportFormats = testSupportedReportFormats
	}
	if len(obs.StreamValues) == 0 {
		b, err := encodeObservation(obs, nil)
		require.NoError(t, err)
		return b
	}
	// Round 2 is the earliest a cycle can start, since round 1 observes
	// nothing. It is fresh in rounds 2 to 2+MaxStreamValueAgeRounds, after which
	// the contribution is left out. Tests running past it, and tests of the
	// freshness rule, set it explicitly.
	cycleStartSeqNr := obs.CycleStartSeqNr
	if cycleStartSeqNr == 0 {
		cycleStartSeqNr = 2
	}
	payload, err := marshalStreamValues(obs.StreamValues, cycleStartSeqNr, 0)
	require.NoError(t, err)
	handle, err := testBlobs.BroadcastBlob(tests.Context(t), payload, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: 0})
	require.NoError(t, err)
	handleBytes, err := handle.MarshalBinary()
	require.NoError(t, err)
	b, err := encodeObservation(obs, [][]byte{handleBytes})
	require.NoError(t, err)
	return b
}

// --- tests ---

func Test_Observation_WireRoundTrip(t *testing.T) {
	ctx := tests.Context(t)
	obs := Observation{
		ShouldRetire:                    true,
		ObservationTimestampNanoseconds: 123456789,
		RemoveChannelIDs:                map[llotypes.ChannelID]struct{}{7: {}},
		UpdateChannelDefinitions: llotypes.ChannelDefinitions{
			1: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}},
		},
	}
	enc, err := encodeObservation(obs, nil)
	require.NoError(t, err)

	got, err := fetchBlobsAndDecodeObservation(ctx, enc, nil, nil)
	require.NoError(t, err)

	assert.Equal(t, obs.ShouldRetire, got.ShouldRetire)
	assert.Equal(t, obs.ObservationTimestampNanoseconds, got.ObservationTimestampNanoseconds)
	assert.Equal(t, obs.RemoveChannelIDs, got.RemoveChannelIDs)
	require.Contains(t, got.UpdateChannelDefinitions, llotypes.ChannelID(1))
	require.Empty(t, got.StreamValues)
}

// Test_Observation_StreamValuesNeverInline pins the invariant that stream values
// are only ever disseminated by blob: an encoded observation carries no inline
// stream values even when the Observation struct holds some.
func Test_Observation_StreamValuesNeverInline(t *testing.T) {
	ctx := tests.Context(t)
	obs := Observation{
		ObservationTimestampNanoseconds: 1,
		StreamValues:                    protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(42))},
	}
	enc, err := encodeObservation(obs, nil)
	require.NoError(t, err)

	got, err := fetchBlobsAndDecodeObservation(ctx, enc, nil, nil)
	require.NoError(t, err)
	require.Empty(t, got.StreamValues, "stream values must travel in a blob, never inline")
}

// Test_Observation_BlobRoundTrip covers the blob path end to end: the pump's
// serialized payload is broadcast, referenced by handle, and recovered by the
// decoder through the fetcher.
func Test_Observation_BlobRoundTrip(t *testing.T) {
	ctx := tests.Context(t)
	sv := protocol.StreamValues{}
	for i := 0; i < 500; i++ {
		sv[llotypes.StreamID(i)] = protocol.ToDecimal(decimal.NewFromInt(int64(i)))
	}
	payload, err := marshalStreamValues(sv, 1, 0)
	require.NoError(t, err)

	bc := newFakeBroadcaster()
	handle, err := bc.BroadcastBlob(ctx, payload, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: 5})
	require.NoError(t, err)
	handleBytes, err := handle.MarshalBinary()
	require.NoError(t, err)

	enc, err := encodeObservation(Observation{ObservationTimestampNanoseconds: 1}, [][]byte{handleBytes})
	require.NoError(t, err)

	got, err := fetchBlobsAndDecodeObservation(ctx, enc, bc, nil)
	require.NoError(t, err)
	require.Len(t, got.StreamValues, len(sv))
	require.True(t, equalStreamValue(sv[100], got.StreamValues[100]))

	// Without a fetcher the reference is unusable, and that must be classified
	// as a node-local blob-fetch failure rather than a malformed observation.
	_, err = fetchBlobsAndDecodeObservation(ctx, enc, nil, nil)
	var bfErr *blobFetchError
	require.ErrorAs(t, err, &bfErr)
}

func Test_StateTransition_Bootstrap(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	aos := []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}
	precBytes, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
	require.NoError(t, err)

	// Lifecycle should be production (no predecessor).
	require.Equal(t, string(protocol.LifeCycleStageProduction), string(kv.m[string(keyLifecycle)]))

	prec, err := decodePrecursor(precBytes)
	require.NoError(t, err)
	require.Equal(t, protocol.LifeCycleStageProduction, prec.LifeCycleStage)

	// No reports on the initial round.
	reports, err := p.Reports(ctx, 1, precBytes)
	require.NoError(t, err)
	require.Empty(t, reports)
}

func Test_FullRound_AddChannelThenReport(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	// Round 1: bootstrap.
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)

	channelDef := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatJSON,
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
	}

	// Round 2 (seqNr=2): four oracles vote to add channel 1.
	addObs := Observation{
		ObservationTimestampNanoseconds: 1_000,
		UpdateChannelDefinitions:        llotypes.ChannelDefinitions{1: channelDef},
	}
	addAOs := []ocrtypes.AttributedObservation{}
	for i := 0; i < 4; i++ {
		addAOs = append(addAOs, ao(i, mustEncodeObs(t, addObs)))
	}
	prec2, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, addAOs, kv, testBlobs)
	require.NoError(t, err)

	// The definition is persisted, but the addition is deferred: it is not in
	// effect for round 2, so nothing is reportable.
	require.Contains(t, kvChannelDefs(t, kv), llotypes.ChannelID(1))
	reports2, err := p.Reports(ctx, 2, prec2)
	require.NoError(t, err)
	require.Empty(t, reports2)

	valObs := func(ts uint64) []ocrtypes.AttributedObservation {
		obs := Observation{
			ObservationTimestampNanoseconds: ts,
			StreamValues:                    protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(42))},
		}
		aos := []ocrtypes.AttributedObservation{}
		for i := 0; i < 4; i++ {
			aos = append(aos, ao(i, mustEncodeObs(t, obs)))
		}
		return aos
	}

	// Round 3: the channel is now in effect and gets its first watermark
	// (validAfter == obsTs), so it is still not reportable.
	prec3, err := p.StateTransition(ctx, 3, ocrtypes.AttributedQuery{}, valObs(2_000), kv, testBlobs)
	require.NoError(t, err)
	reports3, err := p.Reports(ctx, 3, prec3)
	require.NoError(t, err)
	require.Empty(t, reports3)

	// Round 4: later timestamp + stream observations -> reportable.
	prec4, err := p.StateTransition(ctx, 4, ocrtypes.AttributedQuery{}, valObs(3_000), kv, testBlobs)
	require.NoError(t, err)

	reports4, err := p.Reports(ctx, 4, prec4)
	require.NoError(t, err)
	require.Len(t, reports4, 1)
	assert.Equal(t, llotypes.ReportFormatJSON, reports4[0].ReportWithInfo.Info.ReportFormat)
}

func Test_StateTransition_ContributionFloor(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t) // F=1, AggregationFaultTolerance=1, floor 3
	require.Equal(t, 3, p.minContributions())
	kv := newMemKV()

	channelDef := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatJSON,
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
	}
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	addAOs := []ocrtypes.AttributedObservation{}
	for i := 0; i < 4; i++ {
		addAOs = append(addAOs, ao(i, mustEncodeObs(t, Observation{
			ObservationTimestampNanoseconds: 1_000,
			UpdateChannelDefinitions:        llotypes.ChannelDefinitions{1: channelDef},
		})))
	}
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, addAOs, kv, testBlobs)
	require.NoError(t, err)

	// contributors oracles carry stream 100; the rest take part in the round
	// without contributing a value for it, which is exactly the population
	// collapse the floor guards against.
	valObs := func(ts uint64, contributors int) []ocrtypes.AttributedObservation {
		aos := []ocrtypes.AttributedObservation{}
		for i := 0; i < 4; i++ {
			obs := Observation{ObservationTimestampNanoseconds: ts}
			if i < contributors {
				obs.StreamValues = protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(42))}
			}
			aos = append(aos, ao(i, mustEncodeObs(t, obs)))
		}
		return aos
	}

	// The channel takes its first watermark this round.
	_, err = p.StateTransition(ctx, 3, ocrtypes.AttributedQuery{}, valObs(2_000, 3), kv, testBlobs)
	require.NoError(t, err)

	// Two contributions do not meet the floor: no aggregate, so the channel is
	// unreportable rather than dropped at encode time.
	prec, err := p.StateTransition(ctx, 4, ocrtypes.AttributedQuery{}, valObs(3_000, 2), kv, testBlobs)
	require.NoError(t, err)
	out, err := decodePrecursor(prec)
	require.NoError(t, err)
	require.Empty(t, out.ReportableChannelIDs)
	require.NotContains(t, out.StreamAggregates, llotypes.StreamID(100))
	validAfter := out.ValidAfterNanoseconds[1]
	reports, err := p.Reports(ctx, 4, prec)
	require.NoError(t, err)
	require.Empty(t, reports)

	// Three contributions meet the floor, so the stream aggregates. The
	// watermark held over the round that emitted nothing, so this report
	// covers it.
	prec, err = p.StateTransition(ctx, 5, ocrtypes.AttributedQuery{}, valObs(4_000, 3), kv, testBlobs)
	require.NoError(t, err)
	out, err = decodePrecursor(prec)
	require.NoError(t, err)
	require.Contains(t, out.StreamAggregates, llotypes.StreamID(100))
	require.Equal(t, validAfter, out.ValidAfterNanoseconds[1])
	reports, err = p.Reports(ctx, 5, prec)
	require.NoError(t, err)
	require.Len(t, reports, 1)
}

func Test_Precursor_RoundTrip_And_Determinism(t *testing.T) {
	p := precursor{
		LifeCycleStage:                  protocol.LifeCycleStageProduction,
		ObservationTimestampNanoseconds: 999,
		ChannelDefinitions: llotypes.ChannelDefinitions{
			1: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}},
			2: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 200, Aggregator: llotypes.AggregatorMedian}}},
		},
		ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{1: 100, 2: 200},
		StreamAggregates: protocol.StreamAggregates{
			100: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))},
			200: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(2))},
		},
	}

	b1, err := encodePrecursor(p)
	require.NoError(t, err)
	b2, err := encodePrecursor(p)
	require.NoError(t, err)
	require.Equal(t, b1, b2, "precursor encoding must be deterministic")

	got := decodeResolvedPrecursor(t, b1)
	assert.Equal(t, p.LifeCycleStage, got.LifeCycleStage)
	assert.Equal(t, p.ObservationTimestampNanoseconds, got.ObservationTimestampNanoseconds)
	assert.Equal(t, p.ValidAfterNanoseconds, got.ValidAfterNanoseconds)
	assert.Len(t, got.ChannelDefinitions, 2)
	assert.Len(t, got.StreamAggregates, 2)
}

func Test_StateTransition_Determinism_ShuffledObservations(t *testing.T) {
	ctx := tests.Context(t)

	channelDef := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatJSON,
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
	}
	obs := func(observer int, ts uint64, val int64) ocrtypes.AttributedObservation {
		return ao(observer, mustEncodeObs(t, Observation{
			ObservationTimestampNanoseconds: ts,
			UpdateChannelDefinitions:        llotypes.ChannelDefinitions{1: channelDef},
			StreamValues:                    protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(val))},
		}))
	}

	run := func(order []int) (*memKV, []byte) {
		p := testPlugin(t)
		kv := newMemKV()
		_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
		require.NoError(t, err)
		aos := make([]ocrtypes.AttributedObservation, 0, 4)
		vals := []int64{10, 20, 30, 40}
		for _, i := range order {
			aos = append(aos, obs(i, 1_000, vals[i]))
		}
		prec, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
		require.NoError(t, err)
		return kv, prec
	}

	kvA, precA := run([]int{0, 1, 2, 3})
	kvB, precB := run([]int{3, 2, 1, 0})

	require.Equal(t, precA, precB, "precursor must be identical regardless of observation order")
	require.Equal(t, kvA.m, kvB.m, "KV write-set must be identical regardless of observation order")
}

func Test_fetchBlobsAndDecodeObservation_RejectsHugeHandleCount(t *testing.T) {
	ctx := tests.Context(t)
	// version byte + a uvarint encoding a huge handle count.
	buf := []byte{observationWireVersion}
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], ^uint64(0)) // max uint64
	buf = append(buf, tmp[:n]...)
	_, err := fetchBlobsAndDecodeObservation(ctx, buf, nil, nil)
	require.Error(t, err, "must reject an oversized handle count instead of allocating")
	require.Contains(t, err.Error(), "too many blobs")
}

func Test_TimeResolutionOverlap(t *testing.T) {
	// Channels carry encodable values, so a not reportable result can only
	// come from the overlap check or from opts that do not decode.
	mkPrec := func(format llotypes.ReportFormat, opts []byte, validAfterNs, obsTsNs uint64) precursor {
		one := protocol.ToDecimal(decimal.NewFromInt(1))
		third := llotypes.Stream{StreamID: 3, Aggregator: llotypes.AggregatorMedian}
		var thirdValue protocol.StreamValue = one
		if format == llotypes.ReportFormatEVMPremiumLegacy {
			third.Aggregator = llotypes.AggregatorQuote
			thirdValue = &protocol.Quote{Bid: decimal.NewFromInt(1), Benchmark: decimal.NewFromInt(1), Ask: decimal.NewFromInt(1)}
		}
		return precursor{
			LifeCycleStage:                  protocol.LifeCycleStageProduction,
			ObservationTimestampNanoseconds: obsTsNs,
			ChannelDefinitions: llotypes.ChannelDefinitions{1: {ReportFormat: format, Opts: opts, Streams: []llotypes.Stream{
				{StreamID: 1, Aggregator: llotypes.AggregatorMedian},
				{StreamID: 2, Aggregator: llotypes.AggregatorMedian},
				third,
			}}},
			ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{1: validAfterNs},
			StreamAggregates: protocol.StreamAggregates{
				1: {llotypes.AggregatorMedian: one},
				2: {llotypes.AggregatorMedian: one},
				3: {third.Aggregator: thirdValue},
			},
		}
	}
	unpackedOpts := func(resolution string) []byte {
		return []byte(`{` + resolution + `"abi":[{"type":"int192"}]}`)
	}

	const (
		sec1a = 1_500_000_000 // second 1
		sec1b = 1_900_000_000 // second 1 (later ns, same second)
		sec2  = 2_100_000_000 // second 2

		ms1500b = 1_500_000_900 // same millisecond and microsecond as sec1a
		ms1501  = 1_501_000_000 // next millisecond after sec1a
		us1b    = 1_500_000_500 // same microsecond as sec1a
		us2     = 1_500_001_000 // next microsecond after sec1a
	)

	tests := []struct {
		name       string
		format     llotypes.ReportFormat
		opts       []byte
		validAfter uint64
		obsTs      uint64
		reportable bool
	}{
		{"legacy same second -> not reportable", llotypes.ReportFormatEVMPremiumLegacy, nil, sec1a, sec1b, false},
		{"legacy next second -> reportable", llotypes.ReportFormatEVMPremiumLegacy, nil, sec1a, sec2, true},
		{"json same second -> reportable (nanosecond)", llotypes.ReportFormatJSON, nil, sec1a, sec1b, true},
		{"streamlined same second -> reportable (nanosecond)", llotypes.ReportFormatEVMStreamlined, []byte(`{"abi":[{"type":"int192"},{"type":"int192"},{"type":"int192"}]}`), sec1a, sec1b, true},
		// A format without a resolution mapping is refused rather than guessed
		// at nanoseconds, which would skip the overlap guard entirely.
		{"unmapped format next second -> not reportable", llotypes.ReportFormat(1000), nil, sec1a, sec2, false},
		{"unpacked default opts same second -> not reportable (defaults to seconds)", llotypes.ReportFormatEVMABIEncodeUnpacked, unpackedOpts(``), sec1a, sec1b, false},
		{"unpacked explicit ns same second -> reportable", llotypes.ReportFormatEVMABIEncodeUnpacked, unpackedOpts(`"TimeResolution":"ns",`), sec1a, sec1b, true},
		{"unpacked explicit seconds next second -> reportable", llotypes.ReportFormatEVMABIEncodeUnpacked, unpackedOpts(`"TimeResolution":"s",`), sec1a, sec2, true},
		{"unpacked ms same millisecond -> not reportable", llotypes.ReportFormatEVMABIEncodeUnpacked, unpackedOpts(`"TimeResolution":"ms",`), sec1a, ms1500b, false},
		{"unpacked ms next millisecond -> reportable", llotypes.ReportFormatEVMABIEncodeUnpacked, unpackedOpts(`"TimeResolution":"ms",`), sec1a, ms1501, true},
		{"unpacked us same microsecond -> not reportable", llotypes.ReportFormatEVMABIEncodeUnpacked, unpackedOpts(`"TimeResolution":"us",`), sec1a, us1b, false},
		{"unpacked us next microsecond -> reportable", llotypes.ReportFormatEVMABIEncodeUnpacked, unpackedOpts(`"TimeResolution":"us",`), sec1a, us2, true},
		{"unpacked ns same microsecond -> reportable", llotypes.ReportFormatEVMABIEncodeUnpacked, unpackedOpts(`"TimeResolution":"ns",`), sec1a, us1b, true},
		// The codec cannot encode a channel whose opts do not decode, so it must
		// not be reportable, otherwise validAfter advances over a round that
		// emitted nothing.
		{"unpacked invalid resolution next second -> not reportable", llotypes.ReportFormatEVMABIEncodeUnpacked, unpackedOpts(`"TimeResolution":"bogus",`), sec1a, sec2, false},
		{"unpacked malformed opts next second -> not reportable", llotypes.ReportFormatEVMABIEncodeUnpacked, []byte(`{"not":`), sec1a, sec2, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := mkPrec(tc.format, tc.opts, tc.validAfter, tc.obsTs)
			cache := protocol.NewOptsCache()
			cache.ResetTo(p.ChannelDefinitions)
			got := p.reportableChannels(0, 0, p.supportFor(1), cache, nil)
			if tc.reportable {
				require.Equal(t, []llotypes.ChannelID{1}, got)
			} else {
				require.Empty(t, got)
			}
		})
	}

	// Expr channels also need a calculated aggregate to be reportable at all.
	const exprStreamID = 999
	exprOpts := func(resolution string) []byte {
		return []byte(`{` + resolution + `"abi":[{"type":"int256","expression":"s1","expressionStreamID":999}]}`)
	}
	exprTests := []struct {
		name       string
		opts       []byte
		obsTs      uint64
		reportable bool
	}{
		{"expr default opts same second -> not reportable (defaults to seconds)", exprOpts(``), sec1b, false},
		{"expr explicit seconds same second -> not reportable", exprOpts(`"TimeResolution":"s",`), sec1b, false},
		{"expr explicit seconds next second -> reportable", exprOpts(`"TimeResolution":"s",`), sec2, true},
		{"expr explicit ns same second -> reportable", exprOpts(`"TimeResolution":"ns",`), sec1b, true},
		{"expr ms same millisecond -> not reportable", exprOpts(`"TimeResolution":"ms",`), ms1500b, false},
		{"expr ms next millisecond -> reportable", exprOpts(`"TimeResolution":"ms",`), ms1501, true},
		{"expr us same microsecond -> not reportable", exprOpts(`"TimeResolution":"us",`), us1b, false},
		{"expr us next microsecond -> reportable", exprOpts(`"TimeResolution":"us",`), us2, true},
	}
	for _, tc := range exprTests {
		t.Run(tc.name, func(t *testing.T) {
			p := mkPrec(llotypes.ReportFormatEVMABIEncodeUnpackedExpr, tc.opts, sec1a, tc.obsTs)
			p.StreamAggregates[exprStreamID] = map[llotypes.Aggregator]protocol.StreamValue{
				llotypes.AggregatorCalculated: protocol.ToDecimal(decimal.NewFromInt(3)),
			}
			cache := protocol.NewOptsCache()
			cache.ResetTo(p.ChannelDefinitions)
			got := p.reportableChannels(0, 0, p.supportFor(1), cache, nil)
			if tc.reportable {
				require.Equal(t, []llotypes.ChannelID{1}, got)
			} else {
				require.Empty(t, got)
			}
		})
	}
}

func Test_DisableNilStreamValues(t *testing.T) {
	cd := llotypes.ChannelDefinition{
		ReportFormat:           llotypes.ReportFormatJSON,
		DisableNilStreamValues: true,
		Streams:                []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}, {StreamID: 200, Aggregator: llotypes.AggregatorMedian}},
	}
	base := func(aggs protocol.StreamAggregates) precursor {
		return precursor{
			LifeCycleStage:                  protocol.LifeCycleStageProduction,
			ObservationTimestampNanoseconds: 2000,
			ChannelDefinitions:              llotypes.ChannelDefinitions{1: cd},
			ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{1: 1000},
			StreamAggregates:                aggs,
		}
	}

	// Missing stream 200 -> not reportable.
	missing := base(protocol.StreamAggregates{100: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))}})
	require.Empty(t, missing.reportableChannels(0, 0, missing.supportFor(1), protocol.NewOptsCache(), nil))

	// Both streams present -> reportable.
	full := base(protocol.StreamAggregates{
		100: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))},
		200: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(2))},
	})
	require.Equal(t, []llotypes.ChannelID{1}, full.reportableChannels(0, 0, full.supportFor(1), protocol.NewOptsCache(), nil))
}

// v31 ignores DisableNilStreamValues: a nil value makes any channel
// unreportable, whatever its format and whichever position the value has.
func Test_IsReportable_NilStreamValue(t *testing.T) {
	streams := []llotypes.Stream{
		{StreamID: 100, Aggregator: llotypes.AggregatorMedian},
		{StreamID: 200, Aggregator: llotypes.AggregatorMedian},
		{StreamID: 300, Aggregator: llotypes.AggregatorQuote},
	}
	// Present values are encodable, so a not reportable result can only come
	// from the missing one.
	allExcept := func(format llotypes.ReportFormat, missing llotypes.StreamID) protocol.StreamAggregates {
		aggs := protocol.StreamAggregates{}
		for _, strm := range streams {
			if strm.StreamID == missing {
				continue
			}
			var v protocol.StreamValue = protocol.ToDecimal(decimal.NewFromInt(1))
			if format == llotypes.ReportFormatEVMPremiumLegacy && strm.Aggregator == llotypes.AggregatorQuote {
				v = &protocol.Quote{Bid: decimal.NewFromInt(1), Benchmark: decimal.NewFromInt(1), Ask: decimal.NewFromInt(1)}
			}
			aggs[strm.StreamID] = map[llotypes.Aggregator]protocol.StreamValue{strm.Aggregator: v}
		}
		return aggs
	}
	optsFor := map[llotypes.ReportFormat][]byte{
		llotypes.ReportFormatEVMABIEncodeUnpacked: []byte(`{"abi":[{"type":"int192"}]}`),
		llotypes.ReportFormatEVMStreamlined:       []byte(`{"abi":[{"type":"int192"},{"type":"int192"},{"type":"int192"}]}`),
	}
	for _, format := range []llotypes.ReportFormat{
		llotypes.ReportFormatJSON,
		llotypes.ReportFormatEVMPremiumLegacy,
		llotypes.ReportFormatEVMABIEncodeUnpacked,
		llotypes.ReportFormatEVMStreamlined,
	} {
		for _, tc := range []struct {
			missing    llotypes.StreamID
			reportable bool
		}{
			{0, true},
			{100, false},
			{300, false},
		} {
			t.Run(format.String()+"/missing="+strconv.Itoa(int(tc.missing)), func(t *testing.T) {
				o := precursor{
					LifeCycleStage:                  protocol.LifeCycleStageProduction,
					ObservationTimestampNanoseconds: 2 * uint64(time.Second),
					ChannelDefinitions:              llotypes.ChannelDefinitions{1: {ReportFormat: format, Streams: streams, Opts: optsFor[format]}},
					ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{1: uint64(time.Second)},
					StreamAggregates:                allExcept(format, tc.missing),
				}
				got := o.reportableChannels(0, 0, o.supportFor(1), protocol.NewOptsCache(), nil)
				if tc.reportable {
					require.Equal(t, []llotypes.ChannelID{1}, got)
				} else {
					require.Empty(t, got)
				}
			})
		}
	}
}

func Test_DisableNilStreamValues_CalculatedStreams(t *testing.T) {
	const (
		base1 = llotypes.StreamID(100)
		base2 = llotypes.StreamID(200)
		expr1 = llotypes.StreamID(900)
	)
	// Nanosecond resolution, so the 1000ns report window is not a seconds overlap.
	validOpts := []byte(`{"TimeResolution":"ns","abi":[{"type":"int256","expression":"Add(s100, s200)","expressionStreamID":900}]}`)

	baseStreams := []llotypes.Stream{
		{StreamID: base1, Aggregator: llotypes.AggregatorMedian},
		{StreamID: base2, Aggregator: llotypes.AggregatorMedian},
	}
	withCalculated := append(append([]llotypes.Stream{}, baseStreams...),
		llotypes.Stream{StreamID: expr1, Aggregator: llotypes.AggregatorCalculated})

	baseAggregates := func() protocol.StreamAggregates {
		return protocol.StreamAggregates{
			base1: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))},
			base2: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(2))},
		}
	}
	evaluatedAggregates := func() protocol.StreamAggregates {
		aggs := baseAggregates()
		aggs[expr1] = map[llotypes.Aggregator]protocol.StreamValue{
			llotypes.AggregatorCalculated: protocol.ToDecimal(decimal.NewFromInt(3)),
		}
		return aggs
	}

	mkPrec := func(disableNil bool, opts []byte, streams []llotypes.Stream, aggs protocol.StreamAggregates) precursor {
		return precursor{
			LifeCycleStage:                  protocol.LifeCycleStageProduction,
			ObservationTimestampNanoseconds: 2000,
			ChannelDefinitions: llotypes.ChannelDefinitions{1: {
				ReportFormat:           llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
				DisableNilStreamValues: disableNil,
				Opts:                   opts,
				Streams:                streams,
			}},
			ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{1: 1000},
			StreamAggregates:      aggs,
		}
	}
	// A cache populated with the channel's opts, as StateTransition would leave it.
	populatedCache := func(o precursor) *protocol.OptsCache {
		c := protocol.NewOptsCache()
		c.ResetTo(o.ChannelDefinitions)
		return c
	}

	t.Run("evaluation failed -> not reportable", func(t *testing.T) {
		// ProcessCalculatedStreams bailed before writing the calculated
		// aggregate; the definition alone looks complete.
		o := mkPrec(true, validOpts, baseStreams, baseAggregates())
		require.Empty(t, o.reportableChannels(0, 0, o.supportFor(1), populatedCache(o), nil))
	})

	t.Run("inline calculated stream but nil aggregate -> not reportable", func(t *testing.T) {
		o := mkPrec(true, validOpts, withCalculated, baseAggregates())
		require.Empty(t, o.reportableChannels(0, 0, o.supportFor(1), populatedCache(o), nil))
	})

	t.Run("fully evaluated -> reportable", func(t *testing.T) {
		o := mkPrec(true, validOpts, withCalculated, evaluatedAggregates())
		require.Equal(t, []llotypes.ChannelID{1}, o.reportableChannels(0, 0, o.supportFor(1), populatedCache(o), nil))
	})

	t.Run("DisableNilStreamValues=false, evaluation failed -> not reportable", func(t *testing.T) {
		// The calculated-stream gate is independent of DisableNilStreamValues,
		// which is about observed values. A missing calculated stream cannot be
		// reported around: the codec has nothing to encode, so Reports skips the
		// report. Treating the channel as reportable would advance validAfter
		// over a round that emitted nothing.
		o := mkPrec(false, validOpts, baseStreams, baseAggregates())
		require.Empty(t, o.reportableChannels(0, 0, o.supportFor(1), populatedCache(o), nil))
	})

	t.Run("DisableNilStreamValues=false, nil observed value -> not reportable", func(t *testing.T) {
		aggs := evaluatedAggregates()
		delete(aggs, base2)
		o := mkPrec(false, validOpts, withCalculated, aggs)
		require.Empty(t, o.reportableChannels(0, 0, o.supportFor(1), populatedCache(o), nil))
	})

	t.Run("DisableNilStreamValues=false, fully evaluated -> reportable", func(t *testing.T) {
		o := mkPrec(false, validOpts, withCalculated, evaluatedAggregates())
		require.Equal(t, []llotypes.ChannelID{1}, o.reportableChannels(0, 0, o.supportFor(1), populatedCache(o), nil))
	})

	t.Run("malformed opts -> not reportable", func(t *testing.T) {
		o := mkPrec(true, []byte(`{"abi":`), withCalculated, evaluatedAggregates())
		require.Empty(t, o.reportableChannels(0, 0, o.supportFor(1), populatedCache(o), nil))
	})

	t.Run("opts declare no expressions -> not reportable", func(t *testing.T) {
		o := mkPrec(true, []byte(`{"abi":[]}`), withCalculated, evaluatedAggregates())
		require.Empty(t, o.reportableChannels(0, 0, o.supportFor(1), populatedCache(o), nil))
	})

	t.Run("cache miss falls back to channel opts -> reportable", func(t *testing.T) {
		o := mkPrec(true, validOpts, withCalculated, evaluatedAggregates())
		require.Equal(t, []llotypes.ChannelID{1}, o.reportableChannels(0, 0, o.supportFor(1), protocol.NewOptsCache(), nil))
	})

	t.Run("cache miss falls back to channel opts -> not reportable when unevaluated", func(t *testing.T) {
		o := mkPrec(true, validOpts, baseStreams, baseAggregates())
		require.Empty(t, o.reportableChannels(0, 0, o.supportFor(1), protocol.NewOptsCache(), nil))
	})
}

func Test_TimestampedAggregate_CarryForward(t *testing.T) {
	p := testPlugin(t) // F=1
	defs := llotypes.ChannelDefinitions{1: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}}

	tsv := func(ts uint64, v int64) protocol.StreamValue {
		return &protocol.TimestampedStreamValue{ObservedAtNanoseconds: ts, StreamValue: protocol.ToDecimal(decimal.NewFromInt(v))}
	}
	carry := map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{}
	roundAgg := func(ts uint64, v int64) *protocol.TimestampedStreamValue {
		out := protocol.StreamAggregates{}
		obs := map[llotypes.StreamID][]protocol.StreamValue{100: {tsv(ts, v), tsv(ts, v), tsv(ts, v)}}
		next := map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{}
		// No history requirements: this test is about carry-forward aggregation.
		require.NoError(t, p.aggregate(carry, next, defs, obs, nil, out, nil, historyRequirements{}, ts))
		carry = next
		res, ok := out[100][llotypes.AggregatorMedian].(*protocol.TimestampedStreamValue)
		require.True(t, ok, "expected a TimestampedStreamValue aggregate")
		return res
	}

	// Round 1: establish ts=100.
	require.Equal(t, uint64(100), roundAgg(100, 5).ObservedAtNanoseconds)
	// Round 2: an older aggregation must NOT overwrite the carried-forward value.
	require.Equal(t, uint64(100), roundAgg(50, 7).ObservedAtNanoseconds)
	// Round 3: a strictly newer aggregation is adopted.
	require.Equal(t, uint64(200), roundAgg(200, 9).ObservedAtNanoseconds)
	// And the newer value is what carries into the next round.
	persisted := carry[100][llotypes.AggregatorMedian]
	require.NotNil(t, persisted)
	require.Equal(t, uint64(200), persisted.ObservedAtNanoseconds)
}

func Test_TimestampedAggregate_CarryForwardOnAggregationFailure(t *testing.T) {
	p := testPlugin(t) // F=1, contribution floor of 3
	defs := llotypes.ChannelDefinitions{1: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}}

	tsv := func(ts uint64, v int64) protocol.StreamValue {
		return &protocol.TimestampedStreamValue{ObservedAtNanoseconds: ts, StreamValue: protocol.ToDecimal(decimal.NewFromInt(v))}
	}

	// A single contribution is below the floor, so the median aggregator fails.
	starved := map[llotypes.StreamID][]protocol.StreamValue{100: {tsv(200, 9)}}

	t.Run("carried value is republished into the precursor", func(t *testing.T) {
		carry := map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{}
		next := map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{}
		out := protocol.StreamAggregates{}

		// Round 1: enough contributions, establishes ts=100.
		healthy := map[llotypes.StreamID][]protocol.StreamValue{100: {tsv(100, 5), tsv(100, 5), tsv(100, 5)}}
		require.NoError(t, p.aggregate(carry, next, defs, healthy, nil, out, nil, historyRequirements{}, 100))
		// Round 2: aggregation fails, the carried value stands in for it.
		carry = next
		next = map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{}
		out = protocol.StreamAggregates{}
		require.NoError(t, p.aggregate(carry, next, defs, starved, nil, out, nil, historyRequirements{}, 200))

		got, ok := out[100][llotypes.AggregatorMedian].(*protocol.TimestampedStreamValue)
		require.True(t, ok, "failed aggregation must still publish the carried value")
		require.Equal(t, uint64(100), got.ObservedAtNanoseconds)

		persisted := next[100][llotypes.AggregatorMedian]
		require.NotNil(t, persisted, "the carry must survive into the next round")
		require.Equal(t, uint64(100), persisted.ObservedAtNanoseconds)
	})

	t.Run("without a carry the pair is absent", func(t *testing.T) {
		carry := map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{}
		next := map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{}
		out := protocol.StreamAggregates{}

		require.NoError(t, p.aggregate(carry, next, defs, starved, nil, out, nil, historyRequirements{}, 200))
		require.NotContains(t, out[100], llotypes.AggregatorMedian)
		require.Empty(t, next)
	})
}

func Test_TimestampedAggregate_RejectsFarFutureTimestamp(t *testing.T) {
	p := testPlugin(t) // F=1
	defs := llotypes.ChannelDefinitions{1: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}}
	key := histKey{streamID: 100, aggregator: llotypes.AggregatorMedian}
	requirements := historyRequirements{depths: map[histKey]uint32{key: 5}}

	const now = uint64(1_000_000_000_000)
	limit := now + maxTimestampedFutureSkew

	tsv := func(ts uint64, v int64) *protocol.TimestampedStreamValue {
		return &protocol.TimestampedStreamValue{ObservedAtNanoseconds: ts, StreamValue: protocol.ToDecimal(decimal.NewFromInt(v))}
	}
	obs := func(ts uint64, v int64) map[llotypes.StreamID][]protocol.StreamValue {
		return map[llotypes.StreamID][]protocol.StreamValue{100: {tsv(ts, v), tsv(ts, v), tsv(ts, v)}}
	}
	carryOf := func(c *protocol.TimestampedStreamValue) map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue {
		m := map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{}
		if c != nil {
			m[100] = map[llotypes.Aggregator]*protocol.TimestampedStreamValue{llotypes.AggregatorMedian: c}
		}
		return m
	}
	// round aggregates one round and returns the published value, the value
	// carried into the next round and the history timestamps.
	round := func(t *testing.T, carry *protocol.TimestampedStreamValue, observations map[llotypes.StreamID][]protocol.StreamValue) (published, carried *protocol.TimestampedStreamValue, history []uint64) {
		t.Helper()
		kv := newCountingKV()
		store := newTestHistoryStore(t, kv)
		require.NoError(t, requirements.apply(store))
		next := carryOf(nil)
		out := protocol.StreamAggregates{}
		require.NoError(t, p.aggregate(carryOf(carry), next, defs, observations, nil, out, store, requirements, now))
		require.NoError(t, store.Flush(kv))

		if v, ok := out[100][llotypes.AggregatorMedian]; ok {
			published = v.(*protocol.TimestampedStreamValue)
		}
		return published, next[100][llotypes.AggregatorMedian], historyTimestamps(readHistoryRecords(t, kv, key.streamID, key.aggregator))
	}

	t.Run("far-future fresh aggregate is rejected and the carry kept", func(t *testing.T) {
		published, carried, history := round(t, tsv(now-1, 5), obs(limit+1, 7))
		require.Equal(t, now-1, published.ObservedAtNanoseconds)
		require.Equal(t, now-1, carried.ObservedAtNanoseconds)
		require.Empty(t, history, "a rejected aggregate must not reach history")
	})

	t.Run("far-future fresh aggregate without a carry leaves the pair absent", func(t *testing.T) {
		published, carried, history := round(t, nil, obs(limit+1, 7))
		require.Nil(t, published)
		require.Nil(t, carried)
		require.Empty(t, history)
	})

	t.Run("far-future carry is dropped and the fresh aggregate adopted", func(t *testing.T) {
		published, carried, history := round(t, tsv(limit+1, 5), obs(now, 7))
		require.Equal(t, now, published.ObservedAtNanoseconds)
		require.Equal(t, now, carried.ObservedAtNanoseconds)
		require.Equal(t, []uint64{now}, history)
	})

	t.Run("far-future carry is dropped when aggregation fails", func(t *testing.T) {
		starved := map[llotypes.StreamID][]protocol.StreamValue{100: {tsv(now, 7)}}
		published, carried, _ := round(t, tsv(limit+1, 5), starved)
		require.Nil(t, published)
		require.Nil(t, carried)
	})

	t.Run("aggregate exactly at the skew limit is adopted", func(t *testing.T) {
		published, carried, history := round(t, tsv(now, 5), obs(limit, 7))
		require.Equal(t, limit, published.ObservedAtNanoseconds)
		require.Equal(t, limit, carried.ObservedAtNanoseconds)
		require.Equal(t, []uint64{limit}, history)
	})
}

func Test_Telemetry(t *testing.T) {
	ctx := tests.Context(t)
	otCh := make(chan *protocol.LLOOutcomeTelemetry, 8)
	rtCh := make(chan *protocol.LLOReportTelemetry, 8)
	p := testPlugin(t)
	p.DonID = 7
	p.OutcomeTelemetryCh = otCh
	p.ReportTelemetryCh = rtCh
	// Emitters with N=4, F=1: seqNr 2 is {2, 3}, seqNr 3 is {3, 0}, seqNr 4 is {0, 1}.
	p.OracleID = 0
	kv := newMemKV()

	channelDef := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}
	obs := func(ts uint64, withVal bool) []ocrtypes.AttributedObservation {
		o := Observation{ObservationTimestampNanoseconds: ts, UpdateChannelDefinitions: llotypes.ChannelDefinitions{1: channelDef}}
		if withVal {
			o.StreamValues = protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(42))}
		}
		aos := make([]ocrtypes.AttributedObservation, 0, 4)
		for i := 0; i < 4; i++ {
			aos = append(aos, ao(i, mustEncodeObs(t, o)))
		}
		return aos
	}

	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	require.Empty(t, otCh, "no outcome telemetry on the bootstrap round")

	// The channel is added at round 2, takes effect at round 3 (where it gets
	// its first watermark) and first reports at round 4.
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, obs(1000, false), kv, testBlobs)
	require.NoError(t, err)
	_, err = p.StateTransition(ctx, 3, ocrtypes.AttributedQuery{}, obs(2000, true), kv, testBlobs)
	require.NoError(t, err)
	prec4, err := p.StateTransition(ctx, 4, ocrtypes.AttributedQuery{}, obs(3000, true), kv, testBlobs)
	require.NoError(t, err)

	require.Len(t, otCh, 2, "one outcome telemetry per non-bootstrap StateTransition this oracle emits for")
	ot := <-otCh
	require.Equal(t, uint32(7), ot.DonId)

	reports, err := p.Reports(ctx, 4, prec4)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	require.Len(t, rtCh, 1, "one report telemetry per emitted report")
	rt := <-rtCh
	require.Equal(t, uint32(7), rt.DonId)
	require.Equal(t, uint32(1), rt.ChannelId)
}

func Test_CalculatedStreams(t *testing.T) {
	p := testPlugin(t)
	cid := llotypes.ChannelID(5)

	definitions := llotypes.ChannelDefinitions{cid: {
		ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
		Opts:         []byte(`{"abi":[{"type":"int256","expression":"Add(s1, s2)","expressionStreamID":999}]}`),
		Streams: []llotypes.Stream{
			{StreamID: 1, Aggregator: llotypes.AggregatorMedian},
			{StreamID: 2, Aggregator: llotypes.AggregatorMedian},
		},
	}}

	channelCache := protocol.NewChannelCache()
	generation, err := loadDefinitions(channelCache, 1, definitions)
	require.NoError(t, err)

	prec := precursor{
		ObservationTimestampNanoseconds: 1000,
		ChannelDefinitions:              definitions,
		StreamAggregates: protocol.StreamAggregates{
			1: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(3))},
			2: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(4))},
		},
	}

	calculated.ProcessCalculatedStreams(p.Logger, prec.ChannelDefinitions, prec.StreamAggregates, prec.ObservationTimestampNanoseconds, generation.Opts(), nil)

	// The calculated stream (999) should hold Add(s1, s2) = 7.
	got := prec.StreamAggregates[999][llotypes.AggregatorCalculated]
	require.NotNil(t, got)
	d, ok := got.(*protocol.Decimal)
	require.True(t, ok)
	require.True(t, d.Decimal().Equal(decimal.NewFromInt(7)), "expected 7, got %s", d.Decimal())

	// The channel definition is left untouched: the calculated stream is derived
	// from the opts, not stored.
	require.Len(t, prec.ChannelDefinitions[cid].Streams, 2)

	// It shows up in the derived stream list instead, as the trailing entry.
	streams, err := protocol.EffectiveStreams(generation.Opts(), prec.ChannelDefinitions[cid], cid)
	require.NoError(t, err)
	require.Len(t, streams, 3)
	require.Equal(t, llotypes.StreamID(999), streams[2].StreamID)
	require.EqualValues(t, llotypes.AggregatorCalculated, streams[2].Aggregator)

	// Deriving twice yields the same list: EffectiveStreams drops any inline
	// calculated entries before appending the declared ones, so a definition
	// written by older code derives identically to one that was never mutated.
	mutated := prec.ChannelDefinitions[cid]
	mutated.Streams = streams
	again, err := protocol.EffectiveStreams(generation.Opts(), mutated, cid)
	require.NoError(t, err)
	require.Equal(t, streams, again)

	// Dry-run helper should accept a valid expression.
	require.NoError(t, calculated.ProcessCalculatedStreamsDryRun("Add(s1, s2)"))
}

func Test_HistoryBackfill(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)

	const (
		targetCID   = llotypes.ChannelID(10)
		backfillCID = llotypes.ChannelID(20)
		fiveSec     = uint64(5_000_000_000)
		eightSec    = uint64(8_000_000_000)
		tenSec      = uint64(10_000_000_000)
	)
	targetCD := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}
	backfillCD := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Opts:         []byte(`{"targetChannelId":10,"observations":{"5":{"100":"1.5"},"8":{"100":"2.5"}}}`),
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
	}
	defs := llotypes.ChannelDefinitions{targetCID: targetCD, backfillCID: backfillCD}

	// Candidate selection advances with the watermark, then completes.
	ts, raw, opts, _, ok := selectBackfillCandidate(defs, map[llotypes.ChannelID]uint64{backfillCID: 0}, tenSec, backfillCID, nil)
	require.True(t, ok)
	require.Equal(t, fiveSec, ts)
	require.Equal(t, uint64(5), raw)
	require.Equal(t, targetCID, opts.TargetChannelID)

	ts2, _, _, _, ok2 := selectBackfillCandidate(defs, map[llotypes.ChannelID]uint64{backfillCID: fiveSec}, tenSec, backfillCID, nil)
	require.True(t, ok2)
	require.Equal(t, eightSec, ts2)

	_, _, _, _, ok3 := selectBackfillCandidate(defs, map[llotypes.ChannelID]uint64{backfillCID: eightSec}, tenSec, backfillCID, nil)
	require.False(t, ok3, "backfill should be complete once watermark passes the last observation")

	// Reports emits the backfill report, encoded with the target channel's format.
	prec := precursor{
		LifeCycleStage:                  protocol.LifeCycleStageProduction,
		ObservationTimestampNanoseconds: tenSec,
		ChannelDefinitions:              defs,
		ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{targetCID: tenSec /* target not reportable */, backfillCID: 0},
		StreamAggregates:                protocol.StreamAggregates{},
	}
	b, err := encodePrecursor(prec.decided(p))
	require.NoError(t, err)
	reports, err := p.Reports(ctx, 2, b)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	require.Equal(t, llotypes.ReportFormatJSON, reports[0].ReportWithInfo.Info.ReportFormat)
}

// validBlobHandleBytes returns the wire encoding of a syntactically valid handle
// for a blob nobody broadcast. It lets a test build an observation that
// *references* a blob (so fetchBlobsAndDecodeObservation reaches the fetch path) while the
// fetch is guaranteed to fail.
func validBlobHandleBytes() []byte {
	handle, err := llotest.NewBlobHandle([]byte("never broadcast"))
	if err != nil {
		panic(err)
	}
	b, err := handle.MarshalBinary()
	if err != nil {
		panic(err)
	}
	return b
}

// Test_fetchBlobsAndDecodeObservation_BlobFetchErrorIsClassified verifies that a failure to
// fetch a referenced blob surfaces as a *blobFetchError, so StateTransition can
// propagate it (uniform retry) instead of silently dropping the observation on
// only some oracles (Finding 2).
func Test_fetchBlobsAndDecodeObservation_BlobFetchErrorIsClassified(t *testing.T) {
	ctx := tests.Context(t)
	mainBytes, err := proto.Marshal(&protocol.LLOObservationProto{UnixTimestampNanoseconds: 42})
	require.NoError(t, err)
	frame := frameObservation([][]byte{validBlobHandleBytes()}, mainBytes)

	var bfErr *blobFetchError

	// A failing fetcher -> node-local error, must be a *blobFetchError.
	_, err = fetchBlobsAndDecodeObservation(ctx, frame, &errBroadcaster{}, nil)
	require.Error(t, err)
	require.True(t, errors.As(err, &bfErr), "fetch failure must be a blobFetchError so StateTransition propagates it")

	// A nil fetcher (blob referenced but unfetchable) -> also a *blobFetchError.
	_, err = fetchBlobsAndDecodeObservation(ctx, frame, nil, nil)
	require.Error(t, err)
	require.True(t, errors.As(err, &bfErr))
}

// Test_fetchBlobsAndDecodeObservation_MalformedIsNotBlobFetchError verifies that
// deterministic decode failures (same bytes on every oracle) are NOT classified
// as blobFetchError, so StateTransition still drops just that observation rather
// than aborting the whole round (Finding 2, the other side of the boundary).
func Test_fetchBlobsAndDecodeObservation_MalformedIsNotBlobFetchError(t *testing.T) {
	ctx := tests.Context(t)
	var bfErr *blobFetchError

	// Unknown wire version.
	_, err := fetchBlobsAndDecodeObservation(ctx, []byte{0x02, 0x00}, &errBroadcaster{}, nil)
	require.Error(t, err)
	require.False(t, errors.As(err, &bfErr), "malformed framing must stay droppable, not a blobFetchError")

	// Well-framed but garbage handle bytes: UnmarshalBinary fails deterministically.
	frame := frameObservation([][]byte{{0xFF}}, nil)
	_, err = fetchBlobsAndDecodeObservation(ctx, frame, &errBroadcaster{}, nil)
	require.Error(t, err)
	require.False(t, errors.As(err, &bfErr))
}

// Test_StateTransition_PropagatesBlobFetchFailure is the end-to-end guard for
// Finding 2: when observations reference an unfetchable blob, StateTransition
// must return an error rather than silently dropping them.
func Test_StateTransition_PropagatesBlobFetchFailure(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	// Bootstrap.
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)

	// All four observations reference a blob that cannot be fetched.
	mainBytes, err := proto.Marshal(&protocol.LLOObservationProto{UnixTimestampNanoseconds: 1000})
	require.NoError(t, err)
	frame := frameObservation([][]byte{validBlobHandleBytes()}, mainBytes)
	aos := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		aos = append(aos, ao(i, frame))
	}

	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, aos, kv, &errBroadcaster{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "fetch blob")
}

// Test_StateTransition_FailsOnInvalidObservation checks that an observation
// failing the checks ValidateObservation runs fails the round instead of being
// dropped, so a sample can never shrink below the quorum it was accepted on
// and a divergent validation cannot fork the state.
func Test_StateTransition_FailsOnInvalidObservation(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	t.Run("non-empty observation in round 1", func(t *testing.T) {
		aos := []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, []byte{0x7f})}
		_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
		require.ErrorContains(t, err, "invariant violation: non-empty observation from oracle 2 in round 1")
	})

	// Bootstrap.
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)

	valid := func(i int) ocrtypes.AttributedObservation {
		return ao(i, mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1000}))
	}

	t.Run("malformed framing", func(t *testing.T) {
		aos := []ocrtypes.AttributedObservation{valid(0), valid(1), valid(2), ao(3, []byte{0x7f})}
		_, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
		require.ErrorContains(t, err, "invariant violation: observation from oracle 3 accepted by the leader fails validation on this oracle")
		require.ErrorContains(t, err, "observation decode error")
	})

	t.Run("predecessor field without a predecessor", func(t *testing.T) {
		stray := ao(3, mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1000, AttestedPredecessorRetirement: []byte{1}}))
		aos := []ocrtypes.AttributedObservation{valid(0), valid(1), valid(2), stray}
		_, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
		require.ErrorContains(t, err, "AttestedPredecessorRetirement is not empty even though this instance has no predecessor")
	})

	t.Run("valid observations proceed", func(t *testing.T) {
		aos := []ocrtypes.AttributedObservation{valid(0), valid(1), valid(2)}
		_, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
		require.NoError(t, err)
	})
}

// Test_ObservationQuorum_Byzantine checks the quorum is the Byzantine quorum:
// 2f+1 at n = 3f+1, more above it, never more than n-f, and that
// StateTransition holds the same invariant.
func Test_ObservationQuorum_Byzantine(t *testing.T) {
	ctx := tests.Context(t)
	aosOf := func(n int) []ocrtypes.AttributedObservation {
		aos := make([]ocrtypes.AttributedObservation, 0, n)
		for i := range n {
			aos = append(aos, ao(i, nil))
		}
		return aos
	}

	cases := []struct{ n, f, quorum int }{
		{n: 4, f: 1, quorum: 3},
		{n: 5, f: 1, quorum: 4},
		{n: 7, f: 1, quorum: 5},
		{n: 7, f: 2, quorum: 5},
		{n: 10, f: 3, quorum: 7},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("n=%d f=%d", tc.n, tc.f), func(t *testing.T) {
			p := testPlugin(t)
			p.N, p.F = tc.n, tc.f
			require.GreaterOrEqual(t, tc.quorum, 2*tc.f+1)
			require.LessOrEqual(t, tc.quorum, tc.n-tc.f)

			below, err := p.ObservationQuorum(ctx, 2, ocrtypes.AttributedQuery{}, aosOf(tc.quorum-1), nil, nil)
			require.NoError(t, err)
			require.False(t, below)
			reached, err := p.ObservationQuorum(ctx, 2, ocrtypes.AttributedQuery{}, aosOf(tc.quorum), nil, nil)
			require.NoError(t, err)
			require.True(t, reached)

			_, err = p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, aosOf(tc.quorum-1), newMemKV(), testBlobs)
			require.ErrorContains(t, err, "do not reach the observation quorum")
			_, err = p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, aosOf(tc.quorum), newMemKV(), testBlobs)
			require.NoError(t, err)
		})
	}
}

// equalStreamValue compares two stream values by their binary encoding.
func equalStreamValue(a, b protocol.StreamValue) bool {
	ba, err := a.MarshalBinary()
	if err != nil {
		return false
	}
	bb, err := b.MarshalBinary()
	if err != nil {
		return false
	}
	return string(ba) == string(bb)
}

// captureCodec records the report it was asked to encode, so a test can assert
// on the values report assembly produced.
type captureCodec struct{ got *protocol.Report }

func (c captureCodec) Encode(r protocol.Report, _ llotypes.ChannelDefinition, _ *protocol.OptsCache) ([]byte, error) {
	*c.got = r
	return []byte("ok"), nil
}

func (captureCodec) Verify(llotypes.ChannelDefinition) error { return nil }

var _ protocol.ReportCodec = captureCodec{}

// Test_CalculatedStreams_ReportValues pins the contract report assembly and
// ReportCodecEVMABIEncodeUnpackedExpr share: a report carries the channel's
// observed values followed by one calculated value per declared expression, in
// declaration order, even though the channel definition lists only the observed
// streams.
func Test_CalculatedStreams_ReportValues(t *testing.T) {
	ctx := tests.Context(t)
	cid := llotypes.ChannelID(5)

	var got protocol.Report
	p := testPlugin(t)
	p.ReportCodecs = map[llotypes.ReportFormat]protocol.ReportCodec{
		llotypes.ReportFormatEVMABIEncodeUnpackedExpr: captureCodec{got: &got},
	}

	definitions := llotypes.ChannelDefinitions{cid: {
		ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
		Opts: []byte(`{"abi":[
			{"type":"int256","expression":"Add(s1, s2)","expressionStreamID":998},
			{"type":"int256","expression":"Sub(s1, s2)","expressionStreamID":999}
		]}`),
		Streams: []llotypes.Stream{
			{StreamID: 1, Aggregator: llotypes.AggregatorMedian},
			{StreamID: 2, Aggregator: llotypes.AggregatorMedian},
		},
	}}

	prec := precursor{
		LifeCycleStage:                  protocol.LifeCycleStageProduction,
		ObservationTimestampNanoseconds: 3 * uint64(time.Second),
		ChannelDefinitions:              definitions,
		ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{cid: uint64(time.Second)},
		StreamAggregates: protocol.StreamAggregates{
			1: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(3))},
			2: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(4))},
		},
	}

	cache := protocol.NewOptsCache()
	cache.ResetTo(definitions)
	calculated.ProcessCalculatedStreams(p.Logger, prec.ChannelDefinitions, prec.StreamAggregates, prec.ObservationTimestampNanoseconds, cache, nil)

	precBytes, err := encodePrecursor(prec.decided(p))
	require.NoError(t, err)
	reports, err := p.Reports(ctx, 2, precBytes)
	require.NoError(t, err)
	require.Len(t, reports, 1)

	require.Len(t, got.Values, 4)
	want := []int64{3, 4, 7, -1}
	for i, w := range want {
		d, ok := got.Values[i].(*protocol.Decimal)
		require.True(t, ok, "value %d has type %T", i, got.Values[i])
		require.True(t, d.Decimal().Equal(decimal.NewFromInt(w)), "value %d: expected %d, got %s", i, w, d.Decimal())
	}
}

// Test_Observation_RejectsInlineStreamValues pins the wire contract: a peer that
// inlines stream values is not speaking v31 framing and its observation is
// dropped rather than silently accepted.
func Test_Observation_RejectsInlineStreamValues(t *testing.T) {
	ctx := tests.Context(t)
	sv, err := streamValuesToProto(protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(42))})
	require.NoError(t, err)
	mainBytes, err := proto.Marshal(&protocol.LLOObservationProto{
		UnixTimestampNanoseconds: 1,
		StreamValues:             sv,
	})
	require.NoError(t, err)

	_, err = fetchBlobsAndDecodeObservation(ctx, frameObservation(nil, mainBytes), nil, nil)
	require.ErrorContains(t, err, "inline stream values")

	// Deterministic across oracles, so it must not be a blob-fetch failure.
	var bfErr *blobFetchError
	require.NotErrorAs(t, err, &bfErr)
}

func Test_IsReportable_EffectiveStreamsFailure(t *testing.T) {
	// Reportability and emission share one derivation: isReportable and Reports
	// both go through protocol.EffectiveStreams. A channel whose opts cannot be
	// decoded has no derivable stream list, so Reports could not assemble
	// values for it and reportability must agree, otherwise validAfter advances
	// over a round that emitted nothing.
	cd := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
		Opts:         []byte(`{"not":`),
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
	}
	prec := precursor{
		LifeCycleStage:                  protocol.LifeCycleStageProduction,
		ObservationTimestampNanoseconds: 2_000_000_000,
		ChannelDefinitions:              llotypes.ChannelDefinitions{1: cd},
		ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{1: 1_000_000_000},
		StreamAggregates: protocol.StreamAggregates{
			100: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))},
		},
	}
	require.Empty(t, prec.reportableChannels(0, 0, prec.supportFor(1), protocol.NewOptsCache(), nil))
}

func Test_SelectBackfillCandidate_UnemittableRow(t *testing.T) {
	const (
		targetCID   = llotypes.ChannelID(10)
		backfillCID = llotypes.ChannelID(20)
		tenSec      = uint64(10_000_000_000)
		sevenSec    = uint64(7_000_000_000)
	)
	targetCD := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}

	// Row 5 carries stream 999, not the target's stream 100, so
	// BuildBackfillStreamValues would fail in Reports. Selecting it would advance
	// the watermark past a row that never emitted, and refusing to select past it
	// would stall the backfill on it for good: selection passes over it instead.
	missingStream := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Opts:         []byte(`{"targetChannelId":10,"observations":{"5":{"999":"1.5"}}}`),
	}
	defs := llotypes.ChannelDefinitions{targetCID: targetCD, backfillCID: missingStream}
	_, _, _, skipped, ok := selectBackfillCandidate(defs, map[llotypes.ChannelID]uint64{backfillCID: 0}, tenSec, backfillCID, nil)
	require.False(t, ok, "row missing a target stream must not be selectable")
	require.Equal(t, 1, skipped)

	// Same row shape, but the value is not parseable as a stream value.
	badValue := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Opts:         []byte(`{"targetChannelId":10,"observations":{"5":{"100":"not-a-number"}}}`),
	}
	defs[backfillCID] = badValue
	_, _, _, skipped, ok = selectBackfillCandidate(defs, map[llotypes.ChannelID]uint64{backfillCID: 0}, tenSec, backfillCID, nil)
	require.False(t, ok, "row with an unparseable value must not be selectable")
	require.Equal(t, 1, skipped)

	// A later emittable row is selected past both unemittable ones.
	defs[backfillCID] = llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Opts:         []byte(`{"targetChannelId":10,"observations":{"5":{"999":"1.5"},"6":{"100":"not-a-number"},"7":{"100":"2.5"}}}`),
	}
	ts, raw, _, skipped, ok := selectBackfillCandidate(defs, map[llotypes.ChannelID]uint64{backfillCID: 0}, tenSec, backfillCID, nil)
	require.True(t, ok, "an emittable row after unemittable ones must be selectable")
	require.Equal(t, sevenSec, ts)
	require.Equal(t, uint64(7), raw)
	require.Equal(t, 2, skipped)
}

func Test_SelectBackfillCandidate_TombstonedTarget(t *testing.T) {
	const (
		targetCID   = llotypes.ChannelID(10)
		backfillCID = llotypes.ChannelID(20)
		tenSec      = uint64(10_000_000_000)
	)
	targetCD := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}
	defs := llotypes.ChannelDefinitions{
		targetCID: targetCD,
		backfillCID: {
			ReportFormat: llotypes.ReportFormatHistoryBackfill,
			Opts:         []byte(`{"targetChannelId":10,"observations":{"5":{"100":"1.5"}}}`),
		},
	}
	validAfter := map[llotypes.ChannelID]uint64{backfillCID: 0}

	_, _, _, _, ok := selectBackfillCandidate(defs, validAfter, tenSec, backfillCID, nil)
	require.True(t, ok)

	targetCD.Tombstone = true
	defs[targetCID] = targetCD
	_, _, _, _, ok = selectBackfillCandidate(defs, validAfter, tenSec, backfillCID, nil)
	require.False(t, ok, "a tombstoned target must not be backfilled")
}

// supportFor returns n oracles advertising a report codec for every format the
// precursor's channels use, so tests that are not about the support gate are
// unaffected by it.
func (o precursor) supportFor(n int) map[llotypes.ReportFormat]int {
	support := make(map[llotypes.ReportFormat]int, len(o.ChannelDefinitions))
	for _, cd := range o.ChannelDefinitions {
		support[cd.ReportFormat] = n
	}
	return support
}

// decided sets ReportableChannelIDs the way StateTransition does, with every
// oracle advertising every format, for tests that hand a precursor to Reports
// directly.
func (o precursor) decided(p *Plugin) precursor {
	o.ReportableChannelIDs = o.reportableChannels(p.DefaultMinReportIntervalNanoseconds, p.F, o.supportFor(p.N), nil, nil)
	return o
}

// encodeHotState copies ReportableChannelIDs into the hot state record as
// given, so reportableChannels must return them strictly ascending or oracles
// that agree on the decision would write different bytes.
func Test_ReportableChannels_StrictlyAscending(t *testing.T) {
	const obsTs = 2 * uint64(time.Second)
	o := precursor{
		LifeCycleStage:                  protocol.LifeCycleStageProduction,
		ObservationTimestampNanoseconds: obsTs,
		ChannelDefinitions:              llotypes.ChannelDefinitions{},
		ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{},
		StreamAggregates: protocol.StreamAggregates{
			100: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))},
		},
	}
	var want []llotypes.ChannelID
	for i := range llotypes.ChannelID(200) {
		cid := (i*7919)%1000 + 1
		o.ChannelDefinitions[cid] = jsonChannel()
		// Every third channel is not past its validAfter, so the result is a
		// strict subset of the definitions.
		if i%3 == 0 {
			o.ValidAfterNanoseconds[cid] = obsTs
			continue
		}
		o.ValidAfterNanoseconds[cid] = uint64(time.Second)
		want = append(want, cid)
	}
	slices.Sort(want)

	for range 10 {
		got := o.reportableChannels(0, 0, o.supportFor(1), protocol.NewOptsCache(), nil)
		require.Equal(t, want, got)
		for i := 1; i < len(got); i++ {
			require.Less(t, got[i-1], got[i])
		}
	}
}

func Test_ReportFormatSupportGate(t *testing.T) {
	const cid = llotypes.ChannelID(1)
	cd := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatJSON,
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
	}
	prec := precursor{
		LifeCycleStage:                  protocol.LifeCycleStageProduction,
		ObservationTimestampNanoseconds: 2_000_000_000,
		ChannelDefinitions:              llotypes.ChannelDefinitions{cid: cd},
		ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{cid: 1_000_000_000},
		StreamAggregates: protocol.StreamAggregates{
			100: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))},
		},
	}
	reportable := func(support map[llotypes.ReportFormat]int) []llotypes.ChannelID {
		return prec.reportableChannels(0, 1, support, protocol.NewOptsCache(), nil)
	}
	jsonSupport := func(n int) map[llotypes.ReportFormat]int {
		return map[llotypes.ReportFormat]int{llotypes.ReportFormatJSON: n}
	}

	// f=1 requires 2f+1 = 3 advertised supporters: 2f would only guarantee f+1
	// real encoders if none of the advertisements were lies.
	require.Equal(t, []llotypes.ChannelID{cid}, reportable(jsonSupport(3)))
	require.Empty(t, reportable(jsonSupport(2)))
	require.Empty(t, reportable(jsonSupport(0)))

	// A format no oracle advertises is never reportable, however healthy the
	// channel otherwise is.
	require.Empty(t, reportable(map[llotypes.ReportFormat]int{}))

	// Support is keyed by format, not channel: an unrelated format's coverage
	// does not carry the channel.
	require.Empty(t, reportable(map[llotypes.ReportFormat]int{llotypes.ReportFormatEVMPremiumLegacy: 4}))
}

func Test_ReportFormatSupportGate_Backfill(t *testing.T) {
	const (
		targetCID   = llotypes.ChannelID(10)
		backfillCID = llotypes.ChannelID(20)
		tenSec      = uint64(10_000_000_000)
	)
	defs := llotypes.ChannelDefinitions{
		targetCID: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}},
		backfillCID: {
			ReportFormat: llotypes.ReportFormatHistoryBackfill,
			Opts:         []byte(`{"targetChannelId":10,"observations":{"5":{"100":"1.5"}}}`),
		},
	}
	prec := precursor{
		LifeCycleStage:                  protocol.LifeCycleStageProduction,
		ObservationTimestampNanoseconds: tenSec,
		ChannelDefinitions:              defs,
		ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{targetCID: tenSec /* target not reportable */, backfillCID: 0},
		StreamAggregates:                protocol.StreamAggregates{},
	}

	// The backfill report is encoded with the TARGET's codec, so the target's
	// format is what must be covered. Coverage of history_backfill itself is
	// irrelevant: no codec encodes it.
	targetCovered := map[llotypes.ReportFormat]int{llotypes.ReportFormatJSON: 3}
	require.Equal(t, []llotypes.ChannelID{backfillCID}, prec.reportableChannels(0, 1, targetCovered, protocol.NewOptsCache(), nil))

	backfillCoveredOnly := map[llotypes.ReportFormat]int{llotypes.ReportFormatHistoryBackfill: 4}
	require.Empty(t, prec.reportableChannels(0, 1, backfillCoveredOnly, protocol.NewOptsCache(), nil))
}

func Test_ReportFormatSupportGate_StopsValidAfterAdvance(t *testing.T) {
	// The gate's point: an uncovered channel must not have validAfter advance
	// over a round that emitted nothing. reportedLastRound is what the next
	// round reads to decide the advance, so assert on that.
	const cid = llotypes.ChannelID(1)
	cd := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatJSON,
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
	}
	prec := precursor{
		LifeCycleStage:                  protocol.LifeCycleStageProduction,
		ObservationTimestampNanoseconds: 2_000_000_000,
		ChannelDefinitions:              llotypes.ChannelDefinitions{cid: cd},
		ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{cid: 1_000_000_000},
		StreamAggregates: protocol.StreamAggregates{
			100: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))},
		},
	}

	covered := map[llotypes.ReportFormat]int{llotypes.ReportFormatJSON: 3}
	require.True(t, prec.isReportable(cid, 0, 1, covered, protocol.NewOptsCache(), nil))

	uncovered := map[llotypes.ReportFormat]int{llotypes.ReportFormatJSON: 2}
	require.False(t, prec.isReportable(cid, 0, 1, uncovered, protocol.NewOptsCache(), nil))
}

func Test_Observation_SupportedReportFormats_RoundTrip(t *testing.T) {
	ctx := tests.Context(t)

	// The set is sorted on the wire and collapses back to a set on decode, so
	// one oracle can only ever contribute one vote per format to the tally.
	obs := Observation{
		ObservationTimestampNanoseconds: 1,
		SupportedReportFormats: formatSet(
			llotypes.ReportFormatJSON,
			llotypes.ReportFormatEVMPremiumLegacy,
		),
	}
	b, err := encodeObservation(obs, nil)
	require.NoError(t, err)
	got, err := fetchBlobsAndDecodeObservation(ctx, b, nil, nil)
	require.NoError(t, err)
	require.Equal(t, formatSet(llotypes.ReportFormatEVMPremiumLegacy, llotypes.ReportFormatJSON), got.SupportedReportFormats)
	require.Equal(t, []uint32{uint32(llotypes.ReportFormatEVMPremiumLegacy), uint32(llotypes.ReportFormatJSON)}, sortedFormatsToWire(got.SupportedReportFormats))

	// Duplicate wire entries collapse rather than double counting.
	dup, err := proto.Marshal(&protocol.LLOObservationProto{
		UnixTimestampNanoseconds: 1,
		SupportedReportFormats:   []uint32{uint32(llotypes.ReportFormatJSON), uint32(llotypes.ReportFormatJSON)},
	})
	require.NoError(t, err)
	got, err = fetchBlobsAndDecodeObservation(ctx, frameObservation(nil, dup), nil, nil)
	require.NoError(t, err)
	require.Equal(t, formatSet(llotypes.ReportFormatJSON), got.SupportedReportFormats)

	// An oracle advertising nothing decodes as advertising nothing, rather than
	// as an empty-but-present list.
	b, err = encodeObservation(Observation{ObservationTimestampNanoseconds: 1}, nil)
	require.NoError(t, err)
	got, err = fetchBlobsAndDecodeObservation(ctx, b, nil, nil)
	require.NoError(t, err)
	require.Nil(t, got.SupportedReportFormats)

	// Over-length lists are rejected at decode rather than reaching the tally.
	tooMany := make([]uint32, protocol.MaxObservationSupportedReportFormatsLength+1)
	for i := range tooMany {
		tooMany[i] = uint32(i)
	}
	raw, err := proto.Marshal(&protocol.LLOObservationProto{UnixTimestampNanoseconds: 1, SupportedReportFormats: tooMany})
	require.NoError(t, err)
	_, err = fetchBlobsAndDecodeObservation(ctx, frameObservation(nil, raw), nil, nil)
	require.ErrorContains(t, err, "advertises too many report formats")
}

// Test_DecodeObservation_ChannelVoteBounds checks that over-length channel
// votes are rejected before any blob is fetched: the fetcher fails, so reaching
// it would surface a fetch error instead.
func Test_DecodeObservation_ChannelVoteBounds(t *testing.T) {
	ctx := tests.Context(t)

	removals := make([]uint32, maxObservationChannelRemovals+1)
	for i := range removals {
		removals[i] = uint32(i)
	}
	updates := make(map[uint32]*protocol.LLOChannelDefinitionProto, maxObservationChannelUpdates+1)
	for i := range maxObservationChannelUpdates + 1 {
		updates[uint32(i)] = &protocol.LLOChannelDefinitionProto{}
	}

	for _, tc := range []struct {
		name string
		main *protocol.LLOObservationProto
		err  string
	}{
		{"RemoveChannelIDs", &protocol.LLOObservationProto{UnixTimestampNanoseconds: 1, RemoveChannelIDs: removals}, "removes too many channels"},
		{"UpdateChannelDefinitions", &protocol.LLOObservationProto{UnixTimestampNanoseconds: 1, UpdateChannelDefinitions: updates}, "updates too many channels"},
		{"Opts", &protocol.LLOObservationProto{UnixTimestampNanoseconds: 1, UpdateChannelDefinitions: map[uint32]*protocol.LLOChannelDefinitionProto{
			1: {Opts: make([]byte, protocol.MaxChannelOptsBytes+1)},
		}}, "bytes of opts"},
		{"PackedOpts", &protocol.LLOObservationProto{UnixTimestampNanoseconds: 1, UpdateChannelDefinitions: map[uint32]*protocol.LLOChannelDefinitionProto{
			1: {ReportFormat: uint32(llotypes.ReportFormatEVMABIEncodeUnpacked), PackedOpts: make([]byte, protocol.MaxChannelOptsBytes+1)},
		}}, "bytes of opts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := proto.Marshal(tc.main)
			require.NoError(t, err)
			_, err = fetchBlobsAndDecodeObservation(ctx, frameObservation([][]byte{validBlobHandleBytes()}, raw), &errBroadcaster{}, nil)
			require.ErrorContains(t, err, tc.err)
		})
	}
}

// Test_DecodeObservation_VoteOptsBound checks that votes whose opts read back
// longer in total than maxObservationVoteOptsBytes are refused. Packed ABI
// entries with no type read back as some 15 times their size.
func Test_DecodeObservation_VoteOptsBound(t *testing.T) {
	ctx := tests.Context(t)
	opts := `{"baseUSDFee":"0","expirationWindow":0,"feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[` +
		strings.Repeat(`{"type":""},`, 499) + `{"type":""}]}`
	packed, ok := protocol.PackOpts(llotypes.ReportFormatEVMABIEncodeUnpacked, []byte(opts))
	require.True(t, ok)
	canonical := protocol.CanonicalOpts(llotypes.ReportFormatEVMABIEncodeUnpacked, []byte(opts))

	decode := func(votes int) error {
		updates := make(map[uint32]*protocol.LLOChannelDefinitionProto, votes)
		for i := range votes {
			updates[uint32(i)] = &protocol.LLOChannelDefinitionProto{
				ReportFormat: uint32(llotypes.ReportFormatEVMABIEncodeUnpacked),
				Tombstone:    true,
				PackedOpts:   packed,
			}
		}
		raw, err := proto.Marshal(&protocol.LLOObservationProto{UnixTimestampNanoseconds: 1, UpdateChannelDefinitions: updates})
		require.NoError(t, err)
		_, err = fetchBlobsAndDecodeObservation(ctx, frameObservation(nil, raw), nil, nil)
		return err
	}
	fit := maxObservationVoteOptsBytes / len(canonical)
	require.NoError(t, decode(fit))
	require.ErrorContains(t, decode(fit+1), "bytes of opts")
}

func Test_DecodeObservation_AttestedPredecessorRetirementBound(t *testing.T) {
	ctx := tests.Context(t)

	atLimit, err := proto.Marshal(&protocol.LLOObservationProto{
		UnixTimestampNanoseconds:      1,
		AttestedPredecessorRetirement: make([]byte, protocol.MaxAttestedRetirementReportBytes),
	})
	require.NoError(t, err)
	got, err := fetchBlobsAndDecodeObservation(ctx, frameObservation(nil, atLimit), nil, nil)
	require.NoError(t, err)
	require.Len(t, got.AttestedPredecessorRetirement, protocol.MaxAttestedRetirementReportBytes)

	// Oversized reports are rejected at decode rather than reaching the
	// verification in the state transition.
	overLimit, err := proto.Marshal(&protocol.LLOObservationProto{
		UnixTimestampNanoseconds:      1,
		AttestedPredecessorRetirement: make([]byte, protocol.MaxAttestedRetirementReportBytes+1),
	})
	require.NoError(t, err)
	_, err = fetchBlobsAndDecodeObservation(ctx, frameObservation(nil, overLimit), nil, nil)
	require.ErrorContains(t, err, "attested predecessor retirement of")
}

func Test_Precursor_ReportableChannelIDs_RoundTrip(t *testing.T) {
	defs := llotypes.ChannelDefinitions{
		1: {ReportFormat: llotypes.ReportFormatJSON},
		2: {ReportFormat: llotypes.ReportFormatJSON},
		3: {ReportFormat: llotypes.ReportFormatJSON},
	}
	prec := precursor{
		LifeCycleStage:       protocol.LifeCycleStageProduction,
		ChannelDefinitions:   defs,
		ReportableChannelIDs: []llotypes.ChannelID{3, 1},
	}
	// Encoding must be deterministic: libocr digests the precursor bytes, so
	// two oracles disagreeing on byte order would fail attestation.
	b1, err := encodePrecursor(prec)
	require.NoError(t, err)
	b2, err := encodePrecursor(prec)
	require.NoError(t, err)
	require.Equal(t, b1, b2)

	got, err := decodePrecursor(b1)
	require.NoError(t, err)
	require.Equal(t, []llotypes.ChannelID{1, 3}, got.ReportableChannelIDs)

	// A reportable channel without a definition is rejected on both sides.
	_, err = encodePrecursor(precursor{ChannelDefinitions: defs, ReportableChannelIDs: []llotypes.ChannelID{4}})
	require.ErrorContains(t, err, "reportable channel 4 has no definition")

	encodeRaw := func(ids ...uint32) []byte {
		state, err := encodeChannelStateRecord(defs)
		require.NoError(t, err)
		b, err := proto.Marshal(&protocol.LLOPrecursorProto{ReportableChannelIDs: ids})
		require.NoError(t, err)
		framed, err := framePrecursor(state, b)
		require.NoError(t, err)
		return framed
	}
	missing, err := decodePrecursor(encodeRaw(4))
	require.NoError(t, err)
	_, err = missing.definitions(protocol.NewChannelCache())
	require.ErrorContains(t, err, "reportable channel 4 has no definition")
	// Unsorted or repeated IDs would let Reports emit a channel twice.
	_, err = decodePrecursor(encodeRaw(2, 1))
	require.ErrorContains(t, err, "not strictly ascending")
	_, err = decodePrecursor(encodeRaw(1, 1))
	require.ErrorContains(t, err, "not strictly ascending")
}

// supportAfter returns the codec support per report format that the round after
// a StateTransition reads, from the persisted c/codecs record.
func supportAfter(t *testing.T, p *Plugin, kv ocr3_1types.KeyValueStateReader) map[llotypes.ReportFormat]int {
	t.Helper()
	state, err := loadColdKVState(kv, p.ChannelCache)
	require.NoError(t, err)
	return supportVotesForEffectiveFormats(countSupportByFormat(state.codecSupport), state.channelDefinitions)
}

func Test_StateTransition_TalliesReportFormatSupport(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	require.NoError(t, writeChannelState(kv, 1, llotypes.ChannelDefinitions{
		1: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}}},
	}))

	// Two oracles advertise JSON, one advertises nothing: the tally is a count
	// of advertisements, and an oracle that advertises nothing is not counted.
	obsJSON := mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1, SupportedReportFormats: formatSet(llotypes.ReportFormatJSON)})
	obsNone := mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1, SupportedReportFormats: formatSet()})
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, obsJSON), ao(1, obsJSON), ao(2, obsNone)}, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, 2, supportAfter(t, p, kv)[llotypes.ReportFormatJSON])
}

func Test_StateTransition_ObservationTimestampDoesNotRegress(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)

	obsAt := func(ts uint64) []byte {
		return mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: ts})
	}
	agreedAt := func(seqNr uint64, aos ...ocrtypes.AttributedObservation) uint64 {
		precBytes, err := p.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
		require.NoError(t, err)
		prec, err := decodePrecursor(precBytes)
		require.NoError(t, err)
		return prec.ObservationTimestampNanoseconds
	}

	require.Equal(t, uint64(1_000), agreedAt(2, ao(0, obsAt(1_000)), ao(1, obsAt(1_000)), ao(2, obsAt(1_000))))

	// Node clocks disagree and the quorum that carried the higher stamp is gone:
	// hold the previous timestamp rather than dating a report before a watermark
	// already in use.
	require.Equal(t, uint64(1_000), agreedAt(3, ao(0, obsAt(500)), ao(1, obsAt(500)), ao(2, obsAt(500))))

	// Forward again once the clock passes the floor.
	require.Equal(t, uint64(2_000), agreedAt(4, ao(0, obsAt(2_000)), ao(1, obsAt(2_000)), ao(2, obsAt(2_000))))
}

// With at least 2f+1 observations and at most f of them byzantine, the median
// stays within the honest range however the byzantine values are placed.
func Test_MedianTimestamp_BoundedByHonestRange(t *testing.T) {
	for f := 1; f <= 5; f++ {
		for extraHonest := 0; extraHonest <= f; extraHonest++ {
			honest := make([]uint64, f+1+extraHonest)
			for i := range honest {
				honest[i] = uint64(1_000 + i)
			}
			minHonest, maxHonest := honest[0], honest[len(honest)-1]
			for _, byzantine := range []uint64{0, math.MaxUint64} {
				ts := append([]uint64{}, honest...)
				for range f {
					ts = append(ts, byzantine)
				}
				median := medianTimestamp(ts)
				assert.GreaterOrEqual(t, median, minHonest, "f=%d extraHonest=%d byzantine=%d", f, extraHonest, byzantine)
				assert.LessOrEqual(t, median, maxHonest, "f=%d extraHonest=%d byzantine=%d", f, extraHonest, byzantine)
			}
		}
	}
}

func Test_AheadOfClock(t *testing.T) {
	const now = uint64(1_000_000_000_000)
	assert.False(t, aheadOfClock(now, now))
	assert.False(t, aheadOfClock(now+maxConsensusClockLead, now))
	assert.True(t, aheadOfClock(now+maxConsensusClockLead+1, now))
	assert.False(t, aheadOfClock(0, now))
}

func Test_Observation_StampsTheRoundNotTheSnapshot(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()
	require.NoError(t, writeChannelState(kv, 1, llotypes.ChannelDefinitions{
		1: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}},
	}))
	p.ChannelDefinitionCache = &mockChannelDefinitionCache{}
	p.ShouldRetireCache = &mockShouldRetireCache{}
	bc := newFakeBroadcaster()
	attachPump(t, p, &recordingDataSource{}, bc)

	// Whether or not the pump has a snapshot ready, the stamp is the round time.
	for _, round := range []uint64{2, 3} {
		before := uint64(time.Now().UnixNano()) //nolint:gosec // G115 test clock is positive
		obsBytes, err := p.Observation(ctx, round, ocrtypes.AttributedQuery{}, kv, nil)
		require.NoError(t, err)
		obs, err := fetchBlobsAndDecodeObservation(ctx, obsBytes, bc, nil)
		require.NoError(t, err)
		require.GreaterOrEqual(t, obs.ObservationTimestampNanoseconds, before)
		require.Eventually(t, func() bool { return p.pump.Cycles() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
	}
}

// Codec support accumulates across rounds, so f oracles omitting their
// advertisement cannot drop a format below the 2f+1 threshold.
//
// Counted per round, support could never exceed the 2f+1 observation quorum, so
// the threshold would demand that every observation in a minimal quorum
// advertise the format and any single omission would make every channel of that
// format unreportable.
func Test_StateTransition_CodecSupportAccumulatesAcrossRounds(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	require.NoError(t, writeChannelState(kv, 1, llotypes.ChannelDefinitions{
		1: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}}},
	}))

	values := protocol.StreamValues{1: protocol.ToDecimal(decimal.NewFromInt(1))}
	obsJSON := func(ts uint64) []byte {
		return mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: ts, StreamValues: values, SupportedReportFormats: formatSet(llotypes.ReportFormatJSON)})
	}
	obsNone := func(ts uint64) []byte {
		return mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: ts, StreamValues: values, SupportedReportFormats: formatSet()})
	}

	// All N oracles advertise JSON.
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, obsJSON(10)), ao(1, obsJSON(10)), ao(2, obsJSON(10)), ao(3, obsJSON(10))}, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, p.N, supportAfter(t, p, kv)[llotypes.ReportFormatJSON])

	// A minimal quorum in which one oracle now omits its advertisement. Oracle
	// 3 contributes nothing this round, but its last advertisement still counts,
	// so the format keeps 2f+1 supporters and the channel stays reportable.
	precBytes, err := p.StateTransition(ctx, 3, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, obsJSON(20)), ao(1, obsJSON(20)), ao(2, obsNone(20))}, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, 2*p.F+1, supportAfter(t, p, kv)[llotypes.ReportFormatJSON])
	prec, err := decodePrecursor(precBytes)
	require.NoError(t, err)
	require.Equal(t, []llotypes.ChannelID{1}, prec.ReportableChannelIDs)
}

// One oracle padding its observation with unused report formats must not be
// able to grow the tally the state transition reads: it is keyed by
// oracle-chosen values, so only the formats of effective channels count.
func Test_StateTransition_PrunesUnusedReportFormatSupport(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	require.NoError(t, writeChannelState(kv, 1, llotypes.ChannelDefinitions{
		1: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}}},
	}))

	// Each oracle advertises JSON plus a disjoint block of junk formats, so an
	// unpruned tally would hold 3*MaxObservationSupportedReportFormatsLength-2
	// entries.
	padded := func(oracle int) []byte {
		formats := formatSet(llotypes.ReportFormatJSON)
		for i := 1; i < protocol.MaxObservationSupportedReportFormatsLength; i++ {
			formats[llotypes.ReportFormat(1_000_000+oracle*1_000+i)] = struct{}{}
		}
		return mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1, SupportedReportFormats: formats})
	}
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, padded(0)), ao(1, padded(1)), ao(2, padded(2))}, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, map[llotypes.ReportFormat]int{llotypes.ReportFormatJSON: 3}, supportAfter(t, p, kv))
}

// strictJSONCodec is reportcodec.JSONReportCodec with an extra Verify rule this
// build has and the build that admitted the definition did not: the version
// skew that makes a baseline failure on committed state reachable.
type strictJSONCodec struct {
	reportcodec.JSONReportCodec
	rejectStream llotypes.StreamID
}

func (c strictJSONCodec) Verify(cd llotypes.ChannelDefinition) error {
	for _, strm := range cd.Streams {
		if strm.StreamID == c.rejectStream {
			return errors.New("this build rejects stream " + strconv.Itoa(int(strm.StreamID)))
		}
	}
	return c.JSONReportCodec.Verify(cd)
}

// recordingDataSource records the stream IDs it was asked to observe.
type recordingDataSource struct {
	mu   sync.Mutex
	seen map[llotypes.StreamID]struct{}
}

func (d *recordingDataSource) Observe(_ context.Context, sv protocol.StreamValues, _ DSOpts) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen == nil {
		d.seen = map[llotypes.StreamID]struct{}{}
	}
	for streamID := range sv {
		d.seen[streamID] = struct{}{}
		sv[streamID] = protocol.ToDecimal(decimal.NewFromInt(1))
	}
	return nil
}

func (d *recordingDataSource) streams() []llotypes.StreamID {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]llotypes.StreamID, 0, len(d.seen))
	for streamID := range d.seen {
		out = append(out, streamID)
	}
	return out
}

// Test_Observation_UnverifiableCommittedChannelIsNotFatal covers the
// version-skew case: a channel committed under an older build fails this
// build's codec.Verify. The node must not halt. It keeps observing and,
// crucially, still votes to tombstone the offending channel, which is the first
// step of the only way the DON recovers.
func Test_Observation_UnverifiableCommittedChannelIsNotFatal(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	healthy := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatJSON,
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
	}
	rejected := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatJSON,
		Streams:      []llotypes.Stream{{StreamID: 999, Aggregator: llotypes.AggregatorMedian}},
	}

	// Rounds 1-2: both channels are admitted by a build that accepts them.
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	addObs := Observation{
		ObservationTimestampNanoseconds: 1_000,
		UpdateChannelDefinitions:        llotypes.ChannelDefinitions{1: healthy, 2: rejected},
	}
	addAOs := []ocrtypes.AttributedObservation{}
	for i := 0; i < 4; i++ {
		addAOs = append(addAOs, ao(i, mustEncodeObs(t, addObs)))
	}
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, addAOs, kv, testBlobs)
	require.NoError(t, err)
	require.Contains(t, kvChannelDefs(t, kv), llotypes.ChannelID(2))

	// Now this node upgrades to a build whose codec rejects channel 2, and the
	// definitions file tombstones it so the node has something to vote for.
	p.ReportCodecs = map[llotypes.ReportFormat]protocol.ReportCodec{
		llotypes.ReportFormatJSON: strictJSONCodec{rejectStream: 999},
	}
	p.ChannelCache = protocol.NewChannelCache()
	tombstoned := rejected
	tombstoned.Tombstone = true
	p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: llotypes.ChannelDefinitions{1: healthy, 2: tombstoned}}
	p.ShouldRetireCache = &mockShouldRetireCache{}
	ds := &recordingDataSource{}
	attachPump(t, p, ds, newFakeBroadcaster())

	obsBytes, err := p.Observation(ctx, 3, ocrtypes.AttributedQuery{}, kv, nil)
	require.NoError(t, err, "a committed definition this build rejects must not halt the node")
	obs, err := fetchBlobsAndDecodeObservation(ctx, obsBytes, testBlobs, nil)
	require.NoError(t, err)

	// The tombstone vote is the recovery path, and it is only cast because the
	// verification failure above was not fatal. The channel is live until the
	// tombstone commits, so it is not voted out yet.
	require.Equal(t, tombstoned, obs.UpdateChannelDefinitions[2])
	require.NotContains(t, obs.RemoveChannelIDs, llotypes.ChannelID(2))

	// The rejected channel's streams are still observed: withholding them would
	// only starve the nodes still on the old build, which considers the channel
	// valid and reportable.
	require.Eventually(t, func() bool { return p.pump.Cycles() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
	require.ElementsMatch(t, []llotypes.StreamID{100, 999}, ds.streams())
}

// Test_FullRound_RecoverFromUnverifiableChannel is the end-to-end recovery:
// every node upgrades to a build that rejects a committed channel, and the DON
// keeps making rounds, tombstones the channel and then votes it out.
func Test_FullRound_RecoverFromUnverifiableChannel(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	healthy := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatJSON,
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
	}
	rejected := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatJSON,
		Streams:      []llotypes.Stream{{StreamID: 999, Aggregator: llotypes.AggregatorMedian}},
	}

	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	addObs := Observation{
		ObservationTimestampNanoseconds: 1_000,
		UpdateChannelDefinitions:        llotypes.ChannelDefinitions{1: healthy, 2: rejected},
	}
	addAOs := []ocrtypes.AttributedObservation{}
	for i := 0; i < 4; i++ {
		addAOs = append(addAOs, ao(i, mustEncodeObs(t, addObs)))
	}
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, addAOs, kv, testBlobs)
	require.NoError(t, err)

	p.ReportCodecs = map[llotypes.ReportFormat]protocol.ReportCodec{
		llotypes.ReportFormatJSON: strictJSONCodec{rejectStream: 999},
	}
	p.ChannelCache = protocol.NewChannelCache()

	// Every oracle votes to tombstone the rejected channel, then to remove it,
	// and both rounds are accepted: each observation must also pass
	// ValidateObservation on the new build.
	tombstoned := rejected
	tombstoned.Tombstone = true
	tombstoneObs := Observation{
		ObservationTimestampNanoseconds: 2_000,
		UpdateChannelDefinitions:        llotypes.ChannelDefinitions{2: tombstoned},
		StreamValues:                    protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(42))},
	}
	tombstoneAOs := []ocrtypes.AttributedObservation{}
	for i := 0; i < 4; i++ {
		tombstoneAOs = append(tombstoneAOs, ao(i, mustEncodeObs(t, tombstoneObs)))
	}
	for _, aObs := range tombstoneAOs {
		require.NoError(t, p.ValidateObservation(ctx, 3, ocrtypes.AttributedQuery{}, aObs, kv, testBlobs))
	}
	_, err = p.StateTransition(ctx, 3, ocrtypes.AttributedQuery{}, tombstoneAOs, kv, testBlobs)
	require.NoError(t, err)
	require.True(t, kvChannelDefs(t, kv)[2].Tombstone)

	removeObs := Observation{
		ObservationTimestampNanoseconds: 3_000,
		RemoveChannelIDs:                map[llotypes.ChannelID]struct{}{2: {}},
		StreamValues:                    protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(42))},
	}
	removeAOs := []ocrtypes.AttributedObservation{}
	for i := 0; i < 4; i++ {
		removeAOs = append(removeAOs, ao(i, mustEncodeObs(t, removeObs)))
	}
	for _, aObs := range removeAOs {
		require.NoError(t, p.ValidateObservation(ctx, 4, ocrtypes.AttributedQuery{}, aObs, kv, testBlobs))
	}
	_, err = p.StateTransition(ctx, 4, ocrtypes.AttributedQuery{}, removeAOs, kv, testBlobs)
	require.NoError(t, err)
	require.NotContains(t, kvChannelDefs(t, kv), llotypes.ChannelID(2))
	require.Contains(t, kvChannelDefs(t, kv), llotypes.ChannelID(1))
}

// Test_VoteOnChannels_WithholdsOnlyInadmissibleChannels covers a desired set
// holding channels that fail verification: the node withholds its vote for
// those and still votes on every other update and removal.
func Test_VoteOnChannels_WithholdsOnlyInadmissibleChannels(t *testing.T) {
	channel := func(streamID llotypes.StreamID) llotypes.ChannelDefinition {
		return llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatJSON,
			Streams:      []llotypes.Stream{{StreamID: streamID, Aggregator: llotypes.AggregatorMedian}},
		}
	}
	unknownAggregator := channel(200)
	unknownAggregator.Streams[0].Aggregator = 99
	tombstone := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Tombstone: true}

	vote := func(t *testing.T, p *Plugin, committed, desired llotypes.ChannelDefinitions) Observation {
		t.Helper()
		p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: desired}
		var obs Observation
		p.voteOnChannels(&obs, &kvState{channelDefinitions: committed})
		return obs
	}

	t.Run("an inadmissible addition does not block the others", func(t *testing.T) {
		committed := llotypes.ChannelDefinitions{1: channel(100), 9: tombstone}
		desired := llotypes.ChannelDefinitions{1: channel(100), 2: unknownAggregator, 3: channel(300), 4: {ReportFormat: llotypes.ReportFormatJSON}}
		obs := vote(t, testPlugin(t), committed, desired)
		require.Equal(t, llotypes.ChannelDefinitions{3: channel(300)}, obs.UpdateChannelDefinitions)
		require.Equal(t, map[llotypes.ChannelID]struct{}{9: {}}, obs.RemoveChannelIDs)
	})
	t.Run("an inadmissible change keeps the committed definition", func(t *testing.T) {
		committed := llotypes.ChannelDefinitions{1: channel(100)}
		changed := unknownAggregator
		desired := llotypes.ChannelDefinitions{1: changed, 3: channel(300)}
		obs := vote(t, testPlugin(t), committed, desired)
		require.Equal(t, llotypes.ChannelDefinitions{3: channel(300)}, obs.UpdateChannelDefinitions)
	})
	t.Run("a committed channel this build rejects does not block the others", func(t *testing.T) {
		p := testPlugin(t)
		p.ReportCodecs = map[llotypes.ReportFormat]protocol.ReportCodec{
			llotypes.ReportFormatJSON: strictJSONCodec{rejectStream: 999},
		}
		committed := llotypes.ChannelDefinitions{1: channel(999)}
		desired := llotypes.ChannelDefinitions{1: channel(999), 3: channel(300)}
		obs := vote(t, p, committed, desired)
		require.Equal(t, llotypes.ChannelDefinitions{3: channel(300)}, obs.UpdateChannelDefinitions)
	})
	t.Run("a backfill of a withheld target is withheld with it", func(t *testing.T) {
		p := testPlugin(t)
		p.ReportCodecs[llotypes.ReportFormatJSON] = strictJSONCodec{rejectStream: 200}
		committed := llotypes.ChannelDefinitions{1: channel(100)}
		desired := llotypes.ChannelDefinitions{1: channel(200), 2: backfillOnStream(1, 200), 3: channel(300)}
		obs := vote(t, p, committed, desired)
		require.Equal(t, llotypes.ChannelDefinitions{3: channel(300)}, obs.UpdateChannelDefinitions)
	})
	t.Run("a whole-set finding withholds every update but not removals", func(t *testing.T) {
		committed := llotypes.ChannelDefinitions{9: tombstone}
		desired := llotypes.ChannelDefinitions{}
		for c := range protocol.MaxOutcomeChannelDefinitionsLength + 1 {
			desired[llotypes.ChannelID(c+100)] = channel(100)
		}
		obs := vote(t, testPlugin(t), committed, desired)
		require.Empty(t, obs.UpdateChannelDefinitions)
		require.Equal(t, map[llotypes.ChannelID]struct{}{9: {}}, obs.RemoveChannelIDs)
	})
	t.Run("does not mutate the desired set", func(t *testing.T) {
		committed := llotypes.ChannelDefinitions{1: channel(100)}
		desired := llotypes.ChannelDefinitions{1: unknownAggregator, 2: unknownAggregator}
		obs := vote(t, testPlugin(t), committed, desired)
		require.Empty(t, obs.UpdateChannelDefinitions)
		require.Equal(t, llotypes.ChannelDefinitions{1: unknownAggregator, 2: unknownAggregator}, desired)
	})
}

// Test_VoteOnChannels_NonReconcilingCacheRemovesOnlyTombstones covers a cache
// that ignores the committed set and returns its own set verbatim, like the
// static cache. Live channels missing from it get no remove vote, and only
// committed tombstones missing from it are voted out.
func Test_VoteOnChannels_NonReconcilingCacheRemovesOnlyTombstones(t *testing.T) {
	live := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatJSON,
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
	}
	tombstone := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Tombstone: true}
	committed := llotypes.ChannelDefinitions{1: live, 2: live, 8: tombstone, 9: tombstone}

	vote := func(t *testing.T, desired llotypes.ChannelDefinitions) Observation {
		t.Helper()
		p := testPlugin(t)
		p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: desired}
		var obs Observation
		p.voteOnChannels(&obs, &kvState{channelDefinitions: committed})
		return obs
	}

	t.Run("an empty set removes only tombstones", func(t *testing.T) {
		obs := vote(t, llotypes.ChannelDefinitions{})
		require.Equal(t, map[llotypes.ChannelID]struct{}{8: {}, 9: {}}, obs.RemoveChannelIDs)
		require.Empty(t, obs.UpdateChannelDefinitions)
	})
	t.Run("a partial set removes only absent tombstones", func(t *testing.T) {
		obs := vote(t, llotypes.ChannelDefinitions{2: live, 9: tombstone})
		require.Equal(t, map[llotypes.ChannelID]struct{}{8: {}}, obs.RemoveChannelIDs)
		require.Empty(t, obs.UpdateChannelDefinitions)
	})
}

// Test_Observation_RetirementCacheErrorsAreNotFatal guards the liveness fix:
// both retirement caches read from node-local, asynchronously populated state,
// so a transient failure must not fail the round. The vote is best-effort — a
// single node supplying a valid retirement report is enough, and retirement
// needs a quorum of votes — so the node abstains and carries on.
func Test_Observation_RetirementCacheErrorsAreNotFatal(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	predecessor := ocrtypes.ConfigDigest{0xAB}
	p.PredecessorConfigDigest = &predecessor
	p.PredecessorRetirementReportCache = &mockPredecessorRetirementReportCache{err: errors.New("rpc failure")}
	p.ShouldRetireCache = &mockShouldRetireCache{retire: true, err: errors.New("rpc failure")}
	p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: llotypes.ChannelDefinitions{}}
	kv := newMemKV()

	// Bootstrap -> staging, which is the only stage that reads the predecessor
	// retirement report cache.
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)

	obsBytes, err := p.Observation(ctx, 2, ocrtypes.AttributedQuery{}, kv, nil)
	require.NoError(t, err, "a failing retirement cache must not halt the node")
	obs, err := fetchBlobsAndDecodeObservation(ctx, obsBytes, testBlobs, nil)
	require.NoError(t, err)

	require.Empty(t, obs.AttestedPredecessorRetirement)
	require.False(t, obs.ShouldRetire)
}

func Test_UnreportableTally_CollapsesPerChannelWarnings(t *testing.T) {
	const channels = 50
	out := precursor{
		LifeCycleStage:                  protocol.LifeCycleStageProduction,
		ObservationTimestampNanoseconds: 1_000,
		ChannelDefinitions:              llotypes.ChannelDefinitions{},
		ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{},
		StreamAggregates:                protocol.StreamAggregates{1: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))}},
	}
	for i := 1; i <= channels; i++ {
		cid := llotypes.ChannelID(i) //nolint:gosec // G115 bounded by the loop
		out.ChannelDefinitions[cid] = llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatJSON,
			Streams:      []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}},
		}
		out.ValidAfterNanoseconds[cid] = 1
	}

	// No oracle advertises the format, so every channel fails the same check.
	tally := &unreportableTally{}
	require.Empty(t, out.reportableChannels(0, 1, out.supportFor(0), protocol.NewOptsCache(), tally))

	require.Len(t, tally.reasons, 1, "one reason, not one entry per channel")
	reason := tally.reasons["too few oracles advertise a report codec for this format"]
	require.NotNil(t, reason)
	require.Equal(t, channels, reason.count)
	require.Len(t, reason.channels, maxUnreportableSamples, "the sample is bounded")
	require.Equal(t, []any{"reportFormat", llotypes.ReportFormatJSON, "supporters", 0, "required", 3}, reason.detail)

	// A nil tally is the no-op the predicate-only callers pass.
	require.Empty(t, out.reportableChannels(0, 1, out.supportFor(0), protocol.NewOptsCache(), nil))
}

// Test_IsReportable_TimeGatesRunBeforeValueChecks covers a channel the time
// gates hold back not being tallied for a missing value it would not carry,
// and missing codec support being tallied ahead of a missing value.
func Test_IsReportable_TimeGatesRunBeforeValueChecks(t *testing.T) {
	const (
		cid    = llotypes.ChannelID(1)
		second = uint64(1_000_000_000)
	)
	// Seconds resolution, and no aggregate for the channel's stream.
	out := precursor{
		LifeCycleStage: protocol.LifeCycleStageProduction,
		ChannelDefinitions: llotypes.ChannelDefinitions{cid: {
			ReportFormat: llotypes.ReportFormatEVMPremiumLegacy,
			Streams:      []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}},
		}},
		ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{cid: 10 * second},
		StreamAggregates:      protocol.StreamAggregates{},
	}

	t.Run("min report interval", func(t *testing.T) {
		o := out
		o.ObservationTimestampNanoseconds = 12 * second
		tally := &unreportableTally{}
		require.False(t, o.isReportable(cid, 5*second, 1, o.supportFor(4), protocol.NewOptsCache(), tally))
		require.Empty(t, tally.reasons)
	})

	t.Run("tick overlap", func(t *testing.T) {
		o := out
		o.ObservationTimestampNanoseconds = 10*second + 500_000_000
		tally := &unreportableTally{}
		require.False(t, o.isReportable(cid, 0, 1, o.supportFor(4), protocol.NewOptsCache(), tally))
		require.Empty(t, tally.reasons)
	})

	t.Run("past the time gates", func(t *testing.T) {
		o := out
		o.ObservationTimestampNanoseconds = 11 * second
		tally := &unreportableTally{}
		require.False(t, o.isReportable(cid, 0, 1, o.supportFor(4), protocol.NewOptsCache(), tally))
		require.Contains(t, tally.reasons, "nil stream value")
	})

	t.Run("codec support before values", func(t *testing.T) {
		o := out
		o.ObservationTimestampNanoseconds = 11 * second
		tally := &unreportableTally{}
		require.False(t, o.isReportable(cid, 0, 1, o.supportFor(0), protocol.NewOptsCache(), tally))
		require.Len(t, tally.reasons, 1)
		require.Contains(t, tally.reasons, "too few oracles advertise a report codec for this format")
	})
}

// Test_StateTransition_BackfillValidAfterRequiresPreviousReport covers the
// backfill watermark advancing only over a row the previous round actually
// reported.
func Test_StateTransition_BackfillValidAfterRequiresPreviousReport(t *testing.T) {
	const (
		targetCID   = llotypes.ChannelID(10)
		backfillCID = llotypes.ChannelID(20)
		fiveSec     = uint64(5_000_000_000)
		tenSec      = uint64(10_000_000_000)
	)
	targetCD := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}
	backfillCD := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Opts:         []byte(`{"targetChannelId":10,"observations":{"5":{"100":"1.5"},"8":{"100":"2.5"}}}`),
	}

	// round builds four identical observations at ts.
	round := func(t *testing.T, ts uint64, shape func(*Observation)) []ocrtypes.AttributedObservation {
		t.Helper()
		aos := make([]ocrtypes.AttributedObservation, 0, 4)
		for i := 0; i < 4; i++ {
			obs := Observation{ObservationTimestampNanoseconds: ts}
			if shape != nil {
				shape(&obs)
			}
			aos = append(aos, ao(i, mustEncodeObs(t, obs)))
		}
		return aos
	}

	for _, tc := range []struct {
		name string
		// defs is what the verdict round starts from; shape is how its
		// observations differ from a healthy round.
		defs  llotypes.ChannelDefinitions
		shape func(*Observation)
		want  uint64
	}{
		{
			// Guard 1: a retired instance emits nothing, and retirement is
			// terminal, so an unguarded advance drains the whole backfill.
			name:  "retired instance",
			defs:  llotypes.ChannelDefinitions{targetCID: targetCD, backfillCID: backfillCD},
			shape: func(obs *Observation) { obs.ShouldRetire = true },
			want:  0,
		},
		{
			// Guard 2: selection checks that the channel exists but not that
			// it is live, so a tombstone is invisible to it.
			name: "tombstoned backfill channel",
			defs: func() llotypes.ChannelDefinitions {
				tombstoned := backfillCD
				tombstoned.Tombstone = true
				return llotypes.ChannelDefinitions{targetCID: targetCD, backfillCID: tombstoned}
			}(),
			want: 0,
		},
		{
			// The support gate: no oracle advertises a codec for the target's
			// format, so the verdict round could not certify a report. Codec
			// coverage is not an input to selection. Coverage returns in the
			// next round, which must still not skip the row.
			name: "target format not encodable",
			defs: llotypes.ChannelDefinitions{targetCID: targetCD, backfillCID: backfillCD},
			shape: func(obs *Observation) {
				obs.SupportedReportFormats = formatSet(llotypes.ReportFormatHistoryBackfill)
			},
			want: 0,
		},
		{
			// Selection reads this round's definitions against the previous
			// round's watermark and timestamp. The verdict round has no target
			// channel, so nothing was selectable and nothing was reported; the
			// vote it agrees adds one, which makes the same row selectable in
			// the round that decides the advance.
			name: "target channel added since the verdict",
			defs: llotypes.ChannelDefinitions{backfillCID: backfillCD},
			shape: func(obs *Observation) {
				obs.UpdateChannelDefinitions = llotypes.ChannelDefinitions{targetCID: targetCD}
			},
			want: 0,
		},
		{
			// The verdict round reports and agrees a tombstone on the target.
			// The row was emitted, so the watermark passes it even though
			// nothing is selectable now.
			name: "target tombstoned since the report",
			defs: llotypes.ChannelDefinitions{targetCID: targetCD, backfillCID: backfillCD},
			shape: func(obs *Observation) {
				tombstoned := targetCD
				tombstoned.Tombstone = true
				obs.UpdateChannelDefinitions = llotypes.ChannelDefinitions{targetCID: tombstoned}
			},
			want: fiveSec,
		},
		{
			// Control: the verdict round did report, so the watermark moves to
			// the row it emitted.
			name: "previous round reported",
			defs: llotypes.ChannelDefinitions{targetCID: targetCD, backfillCID: backfillCD},
			want: fiveSec,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tests.Context(t)
			p := testPlugin(t)
			kv := newMemKV()

			// State the verdict round starts from. A candidate is selectable
			// throughout (watermark 0, observations at 5s and 8s), so the
			// advance turns entirely on the verdict.
			require.NoError(t, writeLifecycle(kv, protocol.LifeCycleStageProduction))
			require.NoError(t, writeChannelState(kv, 1, tc.defs))
			require.NoError(t, writeHotState(kv, tenSec,
				map[llotypes.ChannelID]uint64{targetCID: tenSec, backfillCID: 0},
				map[llotypes.ChannelID]llotypes.ChannelID{backfillCID: targetCID},
				nil,
				nil,
				nil, nil, logger.Test(t)))

			// The verdict round.
			_, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, round(t, tenSec+1, tc.shape), kv, testBlobs)
			require.NoError(t, err)
			require.Equal(t, uint64(0), readHotStateForTest(t, kv).validAfterNanoseconds[backfillCID],
				"the verdict round must not have advanced the watermark itself")

			// The round that decides the advance.
			precursorBytes, err := p.StateTransition(ctx, 3, ocrtypes.AttributedQuery{}, round(t, tenSec+2, nil), kv, testBlobs)
			require.NoError(t, err)

			out, err := decodePrecursor(precursorBytes)
			require.NoError(t, err)
			require.Equal(t, tc.want, out.ValidAfterNanoseconds[backfillCID])
		})
	}
}

// recordingCodec keeps every report it encodes.
type recordingCodec struct{ got *[]protocol.Report }

func (c recordingCodec) Encode(r protocol.Report, _ llotypes.ChannelDefinition, _ *protocol.OptsCache) ([]byte, error) {
	*c.got = append(*c.got, r)
	return []byte("ok"), nil
}

func (recordingCodec) Verify(llotypes.ChannelDefinition) error { return nil }

// backfillRows returns a backfill definition for target channel 10 with one
// row at each of the given seconds.
func backfillRows(seconds ...int) llotypes.ChannelDefinition {
	rows := make([]string, len(seconds))
	for i, sec := range seconds {
		rows[i] = fmt.Sprintf(`"%d":{"100":"%d"}`, sec, sec)
	}
	return llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
		Opts:         []byte(`{"targetChannelId":10,"observations":{` + strings.Join(rows, ",") + `}}`),
	}
}

// A vote replacing a backfill channel's rows takes effect in the round after
// the one that reports under the old rows. The watermark must move to the row
// that was reported, not to the first new row.
func Test_StateTransition_BackfillRowsReplaced(t *testing.T) {
	const (
		targetCID   = llotypes.ChannelID(10)
		backfillCID = llotypes.ChannelID(20)
		tenSec      = uint64(10_000_000_000)
	)
	targetCD := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}

	replacement := []llotypes.ChannelDefinition{backfillRows(4, 5, 6)}
	for _, tc := range []struct {
		name string
		// replaceAt is the report during whose round the first vote is
		// agreed, 0 for no vote. Each later vote is agreed a round after the
		// one before.
		replaceAt int
		votes     []llotypes.ChannelDefinition
		want      []uint64
	}{
		{name: "no replacement", want: []uint64{1, 2, 3}},
		{name: "during the first report", replaceAt: 1, votes: replacement, want: []uint64{1, 4, 5, 6}},
		{name: "during the second report", replaceAt: 2, votes: replacement, want: []uint64{1, 2, 4, 5, 6}},
		{name: "during the third report", replaceAt: 3, votes: replacement, want: []uint64{1, 2, 3, 4, 5, 6}},
		{
			name:      "tombstoned without a format, then restored",
			replaceAt: 1,
			votes:     []llotypes.ChannelDefinition{{Tombstone: true}, backfillRows(1, 2, 3)},
			want:      []uint64{1, 2, 3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tests.Context(t)
			p := testPlugin(t)
			var reports []protocol.Report
			p.ReportCodecs = map[llotypes.ReportFormat]protocol.ReportCodec{llotypes.ReportFormatJSON: recordingCodec{got: &reports}}
			kv := newMemKV()
			require.NoError(t, writeLifecycle(kv, protocol.LifeCycleStageProduction))
			require.NoError(t, writeChannelState(kv, 1, llotypes.ChannelDefinitions{targetCID: targetCD, backfillCID: backfillRows(1, 2, 3)}))
			require.NoError(t, writeHotState(kv, tenSec,
				map[llotypes.ChannelID]uint64{targetCID: tenSec, backfillCID: 0},
				map[llotypes.ChannelID]llotypes.ChannelID{backfillCID: targetCID},
				nil, nil, nil, nil, logger.Test(t)))

			votes := tc.votes
			for seqNr := uint64(2); seqNr < 12; seqNr++ {
				obs := Observation{ObservationTimestampNanoseconds: tenSec + seqNr}
				if len(votes) > 0 && (len(votes) < len(tc.votes) || len(reports) == tc.replaceAt-1) {
					obs.UpdateChannelDefinitions = llotypes.ChannelDefinitions{backfillCID: votes[0]}
					votes = votes[1:]
				}
				aos := make([]ocrtypes.AttributedObservation, 4)
				for i := range aos {
					aos[i] = ao(i, mustEncodeObs(t, obs))
				}
				precursorBytes, err := p.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
				require.NoError(t, err)
				_, err = p.Reports(ctx, seqNr, precursorBytes)
				require.NoError(t, err)
			}

			got := make([]uint64, len(reports))
			for i, r := range reports {
				got[i] = r.ObservationTimestampNanoseconds / uint64(time.Second)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// A hot state record written before the reported rows were recorded still
// moves the watermark: the row is selected again from the current definitions.
func Test_StateTransition_BackfillAdvancesFromRecordWithoutReportedRows(t *testing.T) {
	const (
		targetCID   = llotypes.ChannelID(10)
		backfillCID = llotypes.ChannelID(20)
		tenSec      = uint64(10_000_000_000)
	)
	targetCD := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}

	// The record as the writer before the field wrote it: the backfill channel
	// reported, and nothing says which row.
	b, err := deterministicMarshal.Marshal(&protocol.LLOHotStateProto{
		ObservationTimestampNanoseconds: tenSec,
		ValidAfterNanoseconds: []*protocol.LLOChannelIDAndValidAfterNanosecondsProto{
			{ChannelID: targetCID, ValidAfterNanoseconds: tenSec},
			{ChannelID: backfillCID, ValidAfterNanoseconds: 0},
		},
		ReportableChannelIDs: []llotypes.ChannelID{backfillCID},
	})
	require.NoError(t, err)
	b, err = encodeKVRecord(b, "hot state")
	require.NoError(t, err)

	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()
	require.NoError(t, kv.Write(keyHotState, b))
	require.NoError(t, writeLifecycle(kv, protocol.LifeCycleStageProduction))
	require.NoError(t, writeChannelState(kv, 1, llotypes.ChannelDefinitions{targetCID: targetCD, backfillCID: backfillRows(4, 5, 6)}))
	require.Nil(t, readHotStateForTest(t, kv).reportedBackfill)

	aos := make([]ocrtypes.AttributedObservation, 4)
	for i := range aos {
		aos[i] = ao(i, mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: tenSec + 1}))
	}
	precursorBytes, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
	require.NoError(t, err)
	out, err := decodePrecursor(precursorBytes)
	require.NoError(t, err)
	require.Equal(t, 4*uint64(time.Second), out.ValidAfterNanoseconds[backfillCID])

	// The round reports row 5 and records it.
	require.Equal(t, map[llotypes.ChannelID]uint64{backfillCID: 5 * uint64(time.Second)}, readHotStateForTest(t, kv).reportedBackfill)
}

// A watermark belongs to the channel as it was when the watermark was
// created. A channel redefined as another kind, or as a backfill of another
// target, starts again; a tombstone keeps the watermark.
func Test_StateTransition_RedefinedChannelStartsAgain(t *testing.T) {
	const (
		targetCID  = llotypes.ChannelID(10)
		otherCID   = llotypes.ChannelID(11)
		channelCID = llotypes.ChannelID(20)
		tenSec     = uint64(10_000_000_000)
		fourSec    = uint64(4_000_000_000)
		roundTs    = tenSec + uint64(time.Second)
	)
	live := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}
	backfillOf := func(target llotypes.ChannelID) llotypes.ChannelDefinition {
		cd := backfillRows(4, 5, 6)
		cd.Opts = []byte(strings.Replace(string(cd.Opts), `"targetChannelId":10`, fmt.Sprintf(`"targetChannelId":%d`, target), 1))
		return cd
	}
	backfill := map[llotypes.ChannelID]llotypes.ChannelID{channelCID: targetCID}
	for _, tc := range []struct {
		name       string
		watermark  uint64
		backfills  map[llotypes.ChannelID]llotypes.ChannelID
		now        llotypes.ChannelDefinition
		validAfter uint64
	}{
		{"same backfill keeps its row", fourSec, backfill, backfillOf(targetCID), fourSec},
		{"retargeted backfill starts at its first row", fourSec, backfill, backfillOf(otherCID), 0},
		{"backfill turned live starts now", fourSec, backfill, live, roundTs},
		{"live turned backfill starts at its first row", tenSec, nil, backfillOf(targetCID), 0},
		{"tombstone without a format keeps the row", fourSec, backfill, llotypes.ChannelDefinition{Tombstone: true}, fourSec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testPlugin(t)
			kv := newMemKV()
			require.NoError(t, writeLifecycle(kv, protocol.LifeCycleStageProduction))
			require.NoError(t, writeChannelState(kv, 1, llotypes.ChannelDefinitions{targetCID: live, otherCID: live, channelCID: tc.now}))
			require.NoError(t, writeHotState(kv, tenSec,
				map[llotypes.ChannelID]uint64{targetCID: tenSec, otherCID: tenSec, channelCID: tc.watermark},
				tc.backfills, nil, nil, nil, nil, logger.Test(t)))

			aos := make([]ocrtypes.AttributedObservation, 4)
			for i := range aos {
				aos[i] = ao(i, mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: roundTs}))
			}
			precursorBytes, err := p.StateTransition(tests.Context(t), 2, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
			require.NoError(t, err)
			out, err := decodePrecursor(precursorBytes)
			require.NoError(t, err)
			require.Equal(t, tc.validAfter, out.ValidAfterNanoseconds[channelCID])
		})
	}
}

// readHotStateForTest decodes the r/agg record written by the last round.
func readHotStateForTest(t *testing.T, kv *memKV) *kvState {
	t.Helper()
	s := &kvState{
		validAfterNanoseconds: map[llotypes.ChannelID]uint64{},
		reportedLastRound:     map[llotypes.ChannelID]bool{},
		carryForward:          map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{},
	}
	require.NoError(t, readHotState(kv, s, logger.Test(t)))
	return s
}

// A value outside the integer range its format encodes it in would fail Encode.
// It depends on the data, so the channel is unreportable while it lasts and the
// watermark holds, then reports again once the value is back in range.
func Test_IsReportable_ValueOutOfEncodedRange(t *testing.T) {
	cd := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatEVMStreamlined,
		Opts:         []byte(`{"abi":[{"type":"uint8"}]}`),
		Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
	}
	withValue := func(v string) precursor {
		return precursor{
			LifeCycleStage:                  protocol.LifeCycleStageProduction,
			ObservationTimestampNanoseconds: 2 * uint64(time.Second),
			ChannelDefinitions:              llotypes.ChannelDefinitions{1: cd},
			ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{1: uint64(time.Second)},
			StreamAggregates: protocol.StreamAggregates{
				100: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.RequireFromString(v))},
			},
		}
	}
	reportable := func(v string, tally *unreportableTally) []llotypes.ChannelID {
		prec := withValue(v)
		return prec.reportableChannels(0, 0, prec.supportFor(1), nil, tally)
	}
	tally := &unreportableTally{}
	require.Empty(t, reportable("-1", tally))
	require.Contains(t, tally.reasons, "stream value not encodable")
	require.Empty(t, reportable("256", nil))
	require.Equal(t, []llotypes.ChannelID{1}, reportable("255", nil))
}

// Backfill rows are fixed in the opts, so a row whose value is outside the
// target's encoded range can never be emitted. Selection passes over it.
func Test_SelectBackfillCandidate_SkipsUnencodableRow(t *testing.T) {
	const (
		targetCID   = llotypes.ChannelID(10)
		backfillCID = llotypes.ChannelID(20)
		tenSec      = uint64(10_000_000_000)
		sixSec      = uint64(6_000_000_000)
	)
	defs := llotypes.ChannelDefinitions{
		targetCID: {
			ReportFormat: llotypes.ReportFormatEVMStreamlined,
			Opts:         []byte(`{"abi":[{"type":"uint8"}]}`),
			Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
		},
		backfillCID: {
			ReportFormat: llotypes.ReportFormatHistoryBackfill,
			Opts:         []byte(`{"targetChannelId":10,"observations":{"5":{"100":"256"},"6":{"100":"255"}}}`),
		},
	}
	ts, _, _, skipped, ok := selectBackfillCandidate(defs, map[llotypes.ChannelID]uint64{backfillCID: 0}, tenSec, backfillCID, nil)
	require.True(t, ok)
	require.Equal(t, sixSec, ts)
	require.Equal(t, 1, skipped)
}

// The precursor carries only the aggregates the reportable channels report,
// including derived calculated streams, which is all Reports reads.
func Test_Precursor_ReportedAggregates(t *testing.T) {
	one := protocol.ToDecimal(decimal.NewFromInt(1))
	prec := precursor{
		ChannelDefinitions: llotypes.ChannelDefinitions{
			1: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}},
			2: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 200, Aggregator: llotypes.AggregatorMedian}}},
			3: {
				ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
				Opts:         []byte(`{"abi":[{"type":"int256","expression":"s1","expressionStreamID":999}]}`),
				Streams:      []llotypes.Stream{{StreamID: 300, Aggregator: llotypes.AggregatorMedian}},
			},
			4: {ReportFormat: llotypes.ReportFormatHistoryBackfill, Opts: []byte(`{"targetChannelId":1}`)},
			5: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}},
		},
		StreamAggregates: protocol.StreamAggregates{
			100: {llotypes.AggregatorMedian: one, llotypes.AggregatorMode: one},
			200: {llotypes.AggregatorMedian: one},
			300: {llotypes.AggregatorMedian: one},
			999: {llotypes.AggregatorCalculated: one},
		},
		ReportableChannelIDs: []llotypes.ChannelID{1, 3, 4, 5},
	}
	reported := prec.reportedAggregates(nil)
	require.Equal(t, []streamAggregate{
		{llotypes.AggregatorMedian, 100, one},
		{llotypes.AggregatorMedian, 300, one},
		{llotypes.AggregatorCalculated, 999, one},
	}, reported)

	// Encoding the list gives the bytes of a precursor that holds just those
	// aggregates.
	prec.ChannelDefinitions = nil
	prec.reported = reported
	_, raw, err := marshalPrecursor(prec)
	require.NoError(t, err)
	prec.reported = nil
	prec.StreamAggregates = protocol.StreamAggregates{
		100: {llotypes.AggregatorMedian: one},
		300: {llotypes.AggregatorMedian: one},
		999: {llotypes.AggregatorCalculated: one},
	}
	_, want, err := marshalPrecursor(prec)
	require.NoError(t, err)
	require.Equal(t, want, raw)
}

// loadDefinitions loads defs into c under seqNr as an encoded c/defs record,
// the way StateTransition and Reports load them.
func loadDefinitions(c *protocol.ChannelCache, seqNr uint64, defs llotypes.ChannelDefinitions) (*protocol.ChannelGeneration, error) {
	return c.Load(seqNr, func() ([]byte, error) { return encodeChannelStateRecord(defs) }, decodeChannelState)
}
