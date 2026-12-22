package llo

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
	"github.com/smartcontractkit/chainlink-data-streams/llo/reportcodec"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
)

// --- mocks for the plugin dependencies ---

type mockChannelDefinitionCache struct{ defs llotypes.ChannelDefinitions }

func (m *mockChannelDefinitionCache) Definitions(previous llotypes.ChannelDefinitions) llotypes.ChannelDefinitions {
	return m.defs
}
func (m *mockChannelDefinitionCache) Start(context.Context) error    { return nil }
func (m *mockChannelDefinitionCache) Close() error                   { return nil }
func (m *mockChannelDefinitionCache) Ready() error                   { return nil }
func (m *mockChannelDefinitionCache) HealthReport() map[string]error { return nil }
func (m *mockChannelDefinitionCache) Name() string                   { return "mockChannelDefinitionCache" }

// mockDataSource is observed from the blob pump goroutine, so its bookkeeping is
// mutex-guarded.
type mockDataSource struct {
	mu    sync.Mutex
	vals  protocol.StreamValues
	calls int
	err   error
}

func (m *mockDataSource) Observe(ctx context.Context, sv protocol.StreamValues, opts DSOpts) error {
	// Exercise the DSOpts accessors.
	_ = opts.VerboseLogging()
	_ = opts.SeqNr()
	_ = opts.ConfigDigest()
	_ = opts.ObservationTimestamp()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.err != nil {
		return m.err
	}
	for k, v := range m.vals {
		sv[k] = v
	}
	return nil
}

func (m *mockDataSource) observeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// blockingDataSource blocks in Observe until released, so tests can observe
// how many cycles the pump runs concurrently.
type blockingDataSource struct {
	release  chan struct{}
	mu       sync.Mutex
	inFlight int
	maxSeen  int
	starts   int
}

func (m *blockingDataSource) Observe(ctx context.Context, sv protocol.StreamValues, opts DSOpts) error {
	m.mu.Lock()
	m.starts++
	m.inFlight++
	if m.inFlight > m.maxSeen {
		m.maxSeen = m.inFlight
	}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.inFlight--
		m.mu.Unlock()
	}()
	select {
	case <-m.release:
	case <-ctx.Done():
	}
	return nil
}

func (m *blockingDataSource) started() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.starts
}

func (m *blockingDataSource) concurrent() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.maxSeen
}

type mockShouldRetireCache struct {
	retire bool
	err    error
}

func (m *mockShouldRetireCache) ShouldRetire(ocrtypes.ConfigDigest) (bool, error) {
	return m.retire, m.err
}

type mockOnchainConfigCodec struct{}

func (mockOnchainConfigCodec) Decode([]byte) (protocol.OnchainConfig, error) {
	return protocol.OnchainConfig{}, nil
}
func (mockOnchainConfigCodec) Encode(protocol.OnchainConfig) ([]byte, error) { return nil, nil }

// testPredecessorSigners is the signer set a fixture node reads from its local
// retirement report cache and votes on.
var testPredecessorSigners = [][]byte{{0x01}, {0x02}, {0x03}, {0x04}}

type mockPredecessorRetirementReportCache struct {
	report protocol.RetirementReport
	err    error
	// noLocalConfig models a node whose config poller has not stored the
	// predecessor config yet, so it cannot vote on the signer set.
	noLocalConfig bool
	// signers overrides testPredecessorSigners; f is the predecessor's f.
	signers [][]byte
	f       uint8
	// attested overrides the attested retirement report the cache returns.
	attested []byte
	// verifyErr makes VerifyAttestedRetirementReport fail deterministically.
	verifyErr error
}

func (m *mockPredecessorRetirementReportCache) localSigners() [][]byte {
	if m.signers != nil {
		return m.signers
	}
	return testPredecessorSigners
}

func (m *mockPredecessorRetirementReportCache) AttestedRetirementReport(ocrtypes.ConfigDigest) ([]byte, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.attested != nil {
		return m.attested, nil
	}
	return []byte("attested"), nil
}
func (m *mockPredecessorRetirementReportCache) CheckAttestedRetirementReport(ocrtypes.ConfigDigest, []byte) (protocol.RetirementReport, error) {
	return m.report, nil
}
func (m *mockPredecessorRetirementReportCache) PredecessorConfig(ocrtypes.ConfigDigest) ([][]byte, uint8, bool) {
	if m.noLocalConfig {
		return nil, 0, false
	}
	return m.localSigners(), m.f, true
}
func (m *mockPredecessorRetirementReportCache) VerifyAttestedRetirementReport(_ ocrtypes.ConfigDigest, signers [][]byte, f uint8, _ []byte) (protocol.RetirementReport, error) {
	if m.verifyErr != nil {
		return protocol.RetirementReport{}, m.verifyErr
	}
	// Verification must run against the agreed set, never the local one.
	if len(signers) == 0 {
		return protocol.RetirementReport{}, errors.New("verify called with an empty signer set")
	}
	return m.report, nil
}

// promotionObs is what a staging node observes once its predecessor has
// retired: the attested retirement report, plus a vote for the predecessor's
// signer set so the DON can agree on it and verify the report against it.
func promotionObs(tsNanoseconds uint64) Observation {
	return Observation{
		ObservationTimestampNanoseconds: tsNanoseconds,
		AttestedPredecessorRetirement:   []byte("attested"),
		PredecessorSigners:              testPredecessorSigners,
	}
}

func jsonChannel() llotypes.ChannelDefinition {
	return llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}}
}

// addChannelRound feeds 4 identical observations voting to add the given channel.
func addChannelRound(t *testing.T, ts uint64, cid llotypes.ChannelID, cd llotypes.ChannelDefinition) []ocrtypes.AttributedObservation {
	obs := Observation{ObservationTimestampNanoseconds: ts, UpdateChannelDefinitions: llotypes.ChannelDefinitions{cid: cd}}
	aos := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		aos = append(aos, ao(i, mustEncodeObs(t, obs)))
	}
	return aos
}

// --- tests ---

// mustEncodeOffchainConfig encodes a v0 offchain config with an explicit
// aggregation fault tolerance, which LLO v31 requires.
func mustEncodeOffchainConfig(t *testing.T, aggregationFaultTolerance uint32) []byte {
	t.Helper()
	b, err := protocol.OffchainConfig{AggregationFaultTolerance: &aggregationFaultTolerance}.Encode()
	require.NoError(t, err)
	return b
}

func Test_Factory_NewReportingPlugin_aggregationFaultTolerance(t *testing.T) {
	ctx := tests.Context(t)
	f := NewPluginFactory(PluginFactoryParams{
		OnchainConfigCodec: mockOnchainConfigCodec{},
		Logger:             logger.Test(t),
	})

	t.Run("refuses to start when unset", func(t *testing.T) {
		_, _, err := f.NewReportingPlugin(ctx, ocr3types.ReportingPluginConfig{N: 4, F: 1, ConfigDigest: ocrtypes.ConfigDigest{9}}, nil)
		require.EqualError(t, err, "NewReportingPlugin: offchain config must set aggregationFaultTolerance explicitly")
	})
	t.Run("refuses to start when it exceeds consensus F", func(t *testing.T) {
		_, _, err := f.NewReportingPlugin(ctx, ocr3types.ReportingPluginConfig{N: 4, F: 1, ConfigDigest: ocrtypes.ConfigDigest{9}, OffchainConfig: mustEncodeOffchainConfig(t, 2)}, nil)
		require.EqualError(t, err, "aggregationFaultTolerance (2) must not exceed consensus F (1): a floor of 5 contributions can never be met from 3 observations")
	})
	t.Run("refuses zero when consensus F is non-zero", func(t *testing.T) {
		_, _, err := f.NewReportingPlugin(ctx, ocr3types.ReportingPluginConfig{N: 4, F: 1, ConfigDigest: ocrtypes.ConfigDigest{9}, OffchainConfig: mustEncodeOffchainConfig(t, 0)}, nil)
		require.EqualError(t, err, "aggregationFaultTolerance must be at least 1 when consensus F (1) is non-zero: a floor of 1 contribution lets a single oracle set an aggregate")
	})
	t.Run("accepts below consensus F", func(t *testing.T) {
		p, _, err := f.NewReportingPlugin(ctx, ocr3types.ReportingPluginConfig{N: 7, F: 2, ConfigDigest: ocrtypes.ConfigDigest{9}, OffchainConfig: mustEncodeOffchainConfig(t, 1), MaxDurationObservation: time.Second}, nil)
		require.NoError(t, err)
		pl, ok := p.(*Plugin)
		require.True(t, ok)
		require.Equal(t, 3, pl.minContributions())
		require.NoError(t, pl.Close())
	})
	t.Run("accepts zero when consensus F is zero", func(t *testing.T) {
		p, _, err := f.NewReportingPlugin(ctx, ocr3types.ReportingPluginConfig{N: 1, F: 0, ConfigDigest: ocrtypes.ConfigDigest{9}, OffchainConfig: mustEncodeOffchainConfig(t, 0), MaxDurationObservation: time.Second}, nil)
		require.NoError(t, err)
		pl, ok := p.(*Plugin)
		require.True(t, ok)
		require.Equal(t, 1, pl.minContributions())
		require.NoError(t, pl.Close())
	})
}

func Test_Factory_NewReportingPlugin_reportCadence(t *testing.T) {
	ctx := tests.Context(t)
	f := NewPluginFactory(PluginFactoryParams{
		OnchainConfigCodec: mockOnchainConfigCodec{},
		Logger:             logger.Test(t),
	})

	encode := func(t *testing.T, protocolVersion uint32, cadence uint64) []byte {
		t.Helper()
		var aggregationFaultTolerance uint32 = 1
		b, err := protocol.OffchainConfig{
			ProtocolVersion:                     protocolVersion,
			DefaultMinReportIntervalNanoseconds: cadence,
			AggregationFaultTolerance:           &aggregationFaultTolerance,
		}.Encode()
		require.NoError(t, err)
		return b
	}

	newPlugin := func(t *testing.T, offchainConfig []byte) error {
		t.Helper()
		p, _, err := f.NewReportingPlugin(ctx, ocr3types.ReportingPluginConfig{N: 4, F: 1, ConfigDigest: ocrtypes.ConfigDigest{9}, OffchainConfig: offchainConfig, MaxDurationObservation: time.Second}, nil)
		if err == nil {
			require.NoError(t, p.Close())
		}
		return err
	}

	// protocol.OffchainConfig.Validate accepts a zero cadence so that v30 groups
	// already configured that way keep running. v31 does not.
	t.Run("refuses to start on a zero cadence", func(t *testing.T) {
		for _, protocolVersion := range []uint32{1, 2} {
			err := newPlugin(t, encode(t, protocolVersion, 0))
			require.EqualError(t, err, fmt.Sprintf("NewReportingPlugin: offchain config must set defaultMinReportIntervalNanoseconds to a non-zero value if protocol version is %d", protocolVersion))
		}
	})

	t.Run("accepts a non-zero cadence", func(t *testing.T) {
		for _, protocolVersion := range []uint32{1, 2} {
			require.NoError(t, newPlugin(t, encode(t, protocolVersion, 1000)))
			require.NoError(t, newPlugin(t, encode(t, protocolVersion, protocol.MaxDefaultMinReportIntervalNanoseconds)))
		}
	})

	t.Run("refuses to start on a cadence above the maximum", func(t *testing.T) {
		for _, protocolVersion := range []uint32{1, 2} {
			err := newPlugin(t, encode(t, protocolVersion, protocol.MaxDefaultMinReportIntervalNanoseconds+1))
			require.EqualError(t, err, fmt.Sprintf("NewReportingPlugin: offchain config defaultMinReportIntervalNanoseconds (%d) exceeds the maximum (%d)", protocol.MaxDefaultMinReportIntervalNanoseconds+1, protocol.MaxDefaultMinReportIntervalNanoseconds))
		}
	})

	// Validate requires a zero cadence on protocol version 0, so the v31 rule
	// must not contradict it.
	t.Run("accepts a zero cadence on protocol version 0", func(t *testing.T) {
		require.NoError(t, newPlugin(t, encode(t, 0, 0)))
	})
}

func Test_Factory_NewReportingPlugin_maxDurationObservation(t *testing.T) {
	ctx := tests.Context(t)
	f := NewPluginFactory(PluginFactoryParams{
		OnchainConfigCodec: mockOnchainConfigCodec{},
		Logger:             logger.Test(t),
	})
	base := ocr3types.ReportingPluginConfig{N: 4, F: 1, ConfigDigest: ocrtypes.ConfigDigest{9}, OffchainConfig: mustEncodeOffchainConfig(t, 1)}

	// The pump derives its observation timeout from this value, so zero would
	// expire every cycle's context before it starts.
	t.Run("refuses to start when not positive", func(t *testing.T) {
		for _, d := range []time.Duration{0, -time.Second} {
			cfg := base
			cfg.MaxDurationObservation = d
			_, _, err := f.NewReportingPlugin(ctx, cfg, nil)
			require.EqualError(t, err, fmt.Sprintf("NewReportingPlugin: MaxDurationObservation (%v) must be positive", d))
		}
	})

	t.Run("refuses to start when not positive even with a blob observation override", func(t *testing.T) {
		f := NewPluginFactory(PluginFactoryParams{
			OnchainConfigCodec:         mockOnchainConfigCodec{},
			Logger:                     logger.Test(t),
			MaxDurationBlobObservation: time.Second,
		})
		_, _, err := f.NewReportingPlugin(ctx, base, nil)
		require.EqualError(t, err, "NewReportingPlugin: MaxDurationObservation (0s) must be positive")
	})

	t.Run("applies the pump timeout defaults", func(t *testing.T) {
		cfg := base
		cfg.MaxDurationObservation = time.Second
		p, _, err := f.NewReportingPlugin(ctx, cfg, nil)
		require.NoError(t, err)
		pump := p.(*Plugin).pump
		require.Equal(t, time.Second, pump.observationTimeout)
		require.Equal(t, defaultBlobBroadcastTimeout, pump.broadcastTimeout)
		require.NoError(t, p.Close())
	})

	t.Run("the broadcast timeout does not follow the blob observation override", func(t *testing.T) {
		f := NewPluginFactory(PluginFactoryParams{
			OnchainConfigCodec:         mockOnchainConfigCodec{},
			Logger:                     logger.Test(t),
			MaxDurationBlobObservation: 2 * time.Second,
		})
		cfg := base
		cfg.MaxDurationObservation = time.Second
		p, _, err := f.NewReportingPlugin(ctx, cfg, nil)
		require.NoError(t, err)
		pump := p.(*Plugin).pump
		require.Equal(t, 2*time.Second, pump.observationTimeout)
		require.Equal(t, defaultBlobBroadcastTimeout, pump.broadcastTimeout)
		require.NoError(t, p.Close())
	})

	t.Run("applies the blob broadcast override", func(t *testing.T) {
		f := NewPluginFactory(PluginFactoryParams{
			OnchainConfigCodec:       mockOnchainConfigCodec{},
			Logger:                   logger.Test(t),
			MaxDurationBlobBroadcast: 3 * time.Second,
		})
		cfg := base
		cfg.MaxDurationObservation = time.Second
		p, _, err := f.NewReportingPlugin(ctx, cfg, nil)
		require.NoError(t, err)
		pump := p.(*Plugin).pump
		require.Equal(t, time.Second, pump.observationTimeout)
		require.Equal(t, 3*time.Second, pump.broadcastTimeout)
		require.NoError(t, p.Close())
	})
}

func Test_Factory_NewReportingPlugin(t *testing.T) {
	ctx := tests.Context(t)
	f := NewPluginFactory(PluginFactoryParams{
		OnchainConfigCodec: mockOnchainConfigCodec{},
		Logger:             logger.Test(t),
	})
	p, info, err := f.NewReportingPlugin(ctx, ocr3types.ReportingPluginConfig{N: 4, F: 1, ConfigDigest: ocrtypes.ConfigDigest{9}, OffchainConfig: mustEncodeOffchainConfig(t, 1), MaxDurationObservation: time.Second}, nil)
	require.NoError(t, err)

	info1, ok := info.(interface{ Validate() error })
	require.True(t, ok)
	require.NoError(t, info1.Validate())

	pl, ok := p.(*Plugin)
	require.True(t, ok)
	require.Equal(t, 4, pl.N)
	require.Equal(t, 1, pl.F)
	require.Equal(t, 1, pl.AggregationFaultTolerance)
	require.Equal(t, 3, pl.minContributions())
	require.NotNil(t, pl.ChannelCache)
	require.NotNil(t, pl.pump)
	require.NoError(t, pl.Close())
}

func Test_Observation_And_Validate_Flow(t *testing.T) {
	ctx := tests.Context(t)
	ds := &mockDataSource{vals: protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(5))}}
	bc := newFakeBroadcaster()
	p := testPlugin(t)
	p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: llotypes.ChannelDefinitions{1: jsonChannel()}}
	p.ShouldRetireCache = &mockShouldRetireCache{}
	attachPump(t, p, ds, bc)
	kv := newMemKV()

	// Query is empty; misc callbacks return their fixed values.
	q, err := p.Query(ctx, 2, kv, nil)
	require.NoError(t, err)
	require.Nil(t, q)
	require.NoError(t, p.Committed(ctx, 2, kv))
	acc, err := p.ShouldAcceptAttestedReport(ctx, 2, ocr3types.ReportWithInfo[llotypes.ReportInfo]{})
	require.NoError(t, err)
	require.True(t, acc)
	tr, err := p.ShouldTransmitAcceptedReport(ctx, 2, ocr3types.ReportWithInfo[llotypes.ReportInfo]{})
	require.NoError(t, err)
	require.True(t, tr)

	// Bootstrap, then add channel 1 via a voting round.
	_, err = p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, addChannelRound(t, 1000, 1, jsonChannel()), kv, testBlobs)
	require.NoError(t, err)

	// Observation at seqNr=3: channel 1 is now in KV, so the pump is fed. The
	// first round finds nothing parked yet (the pump runs off the critical path)
	// and returns an observation with votes only; it kicks a cycle whose snapshot
	// the next round picks up.
	first, err := p.Observation(ctx, 3, ocrtypes.AttributedQuery{}, kv, nil)
	require.NoError(t, err)
	require.NotEmpty(t, first)
	decodedFirst, err := fetchBlobsAndDecodeObservation(ctx, first, bc, nil)
	require.NoError(t, err)
	require.Empty(t, decodedFirst.StreamValues)

	require.Eventually(t, func() bool { return p.pump.Cycles() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
	require.Positive(t, ds.observeCount(), "DataSource.Observe should have been called by the pump")
	require.Positive(t, bc.Broadcasts(), "stream values must be disseminated as a blob")

	obsBytes, err := p.Observation(ctx, 4, ocrtypes.AttributedQuery{}, kv, nil)
	require.NoError(t, err)
	require.NotEmpty(t, obsBytes)
	decoded, err := fetchBlobsAndDecodeObservation(ctx, obsBytes, bc, nil)
	require.NoError(t, err)
	require.Contains(t, decoded.StreamValues, llotypes.StreamID(100))

	// Quorum + validation of the produced observation.
	aos := []ocrtypes.AttributedObservation{ao(0, obsBytes), ao(1, obsBytes), ao(2, obsBytes)}
	reached, err := p.ObservationQuorum(ctx, 4, ocrtypes.AttributedQuery{}, aos, kv, nil)
	require.NoError(t, err)
	require.True(t, reached)
	require.NoError(t, p.ValidateObservation(ctx, 4, ocrtypes.AttributedQuery{}, ao(0, obsBytes), kv, bc))

	// seqNr==1 observation must be empty.
	require.Error(t, p.ValidateObservation(ctx, 1, ocrtypes.AttributedQuery{}, ao(0, []byte{1}), kv, nil))
}

func Test_StateTransition_ChannelRemoval(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, addChannelRound(t, 1000, 1, jsonChannel()), kv, testBlobs)
	require.NoError(t, err)
	tombstone := jsonChannel()
	tombstone.Tombstone = true
	_, err = p.StateTransition(ctx, 3, ocrtypes.AttributedQuery{}, addChannelRound(t, 2000, 1, tombstone), kv, testBlobs)
	require.NoError(t, err)
	require.True(t, kvChannelDefs(t, kv)[1].Tombstone)

	// Round 4: the tombstone is in effect, and four oracles vote to remove it.
	// The definition leaves the persisted (pending) set, and the watermark goes
	// with it: the tombstone doesn't report this round either way.
	removeObs := Observation{ObservationTimestampNanoseconds: 3000, RemoveChannelIDs: map[llotypes.ChannelID]struct{}{1: {}}}
	removeAOs := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		removeAOs = append(removeAOs, ao(i, mustEncodeObs(t, removeObs)))
	}
	_, err = p.StateTransition(ctx, 4, ocrtypes.AttributedQuery{}, removeAOs, kv, testBlobs)
	require.NoError(t, err)
	require.Empty(t, kvChannelDefs(t, kv))
	require.NotContains(t, kvHotState(t, kv).validAfterNanoseconds, llotypes.ChannelID(1))

	nextObs := Observation{ObservationTimestampNanoseconds: 4000}
	nextAOs := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		nextAOs = append(nextAOs, ao(i, mustEncodeObs(t, nextObs)))
	}
	_, err = p.StateTransition(ctx, 5, ocrtypes.AttributedQuery{}, nextAOs, kv, testBlobs)
	require.NoError(t, err)

	require.Empty(t, kvChannelDefs(t, kv))
	hot := kvHotState(t, kv)
	require.NotContains(t, hot.validAfterNanoseconds, llotypes.ChannelID(1))
	require.NotContains(t, hot.reportedLastRound, llotypes.ChannelID(1))
}

func Test_StateTransition_Promotion(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	predecessor := ocrtypes.ConfigDigest{0xAB}
	p.PredecessorConfigDigest = &predecessor
	p.PredecessorRetirementReportCache = &mockPredecessorRetirementReportCache{
		report: protocol.RetirementReport{ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{1: 500}, HistoryBackfill: map[llotypes.ChannelID]llotypes.ChannelID{}},
	}
	kv := newMemKV()
	boot := []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}

	// Bootstrap: staging, because a predecessor is configured.
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, boot, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, string(protocol.LifeCycleStageStaging), string(kv.m[string(keyLifecycle)]))

	// A round carrying a valid attested predecessor retirement report promotes to production.
	promoObs := promotionObs(1000)
	aos := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		aos = append(aos, ao(i, mustEncodeObs(t, promoObs)))
	}
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
	require.NoError(t, err)

	require.Equal(t, string(protocol.LifeCycleStageProduction), string(kv.m[string(keyLifecycle)]))
	// validAfter is seeded from the predecessor's retirement report (gapless handover).
	require.Equal(t, uint64(500), kvHotState(t, kv).validAfterNanoseconds[1])
}

// Test_StateTransition_Promotion_BoundsPromotedValidAfter covers the bound on
// watermarks adopted from the predecessor: a lead within maxConsensusClockLead
// is clock skew and kept, a larger lead is capped at the observation timestamp.
func Test_StateTransition_Promotion_BoundsPromotedValidAfter(t *testing.T) {
	ctx := tests.Context(t)
	const promotionTs = uint64(10 * time.Second)
	p := testPlugin(t)
	predecessor := ocrtypes.ConfigDigest{0xAB}
	p.PredecessorConfigDigest = &predecessor
	p.PredecessorRetirementReportCache = &mockPredecessorRetirementReportCache{
		report: protocol.RetirementReport{ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{
			1: promotionTs + maxConsensusClockLead,
			2: promotionTs + maxConsensusClockLead + 1,
		}, HistoryBackfill: map[llotypes.ChannelID]llotypes.ChannelID{}},
	}
	kv := newMemKV()

	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)

	promoObs := promotionObs(promotionTs)
	aos := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		aos = append(aos, ao(i, mustEncodeObs(t, promoObs)))
	}
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, string(protocol.LifeCycleStageProduction), string(kv.m[string(keyLifecycle)]))

	validAfter := kvHotState(t, kv).validAfterNanoseconds
	require.Equal(t, promotionTs+maxConsensusClockLead, validAfter[1], "a lead within clock skew is kept")
	require.Equal(t, promotionTs, validAfter[2], "a larger lead is capped at the observation timestamp")
}

// Test_StateTransition_Promotion_StagingOnlyChannelTreatedAsNew guards the
// promotion path (Finding 4): a channel the staging instance added itself, that
// is absent from the predecessor's retirement report, was never covered by the
// predecessor's production reports. On promotion it must be reseeded to the
// promotion round's observation timestamp (treated as new), NOT keep its
// carried-forward staging watermark — matching v30.
func Test_StateTransition_Promotion_StagingOnlyChannelTreatedAsNew(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	predecessor := ocrtypes.ConfigDigest{0xAB}
	p.PredecessorConfigDigest = &predecessor
	// The predecessor's retirement report covers channel 1 only.
	p.PredecessorRetirementReportCache = &mockPredecessorRetirementReportCache{
		report: protocol.RetirementReport{ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{1: 500}},
	}
	kv := newMemKV()

	// Bootstrap -> staging.
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)

	// Round 2 (ts=1000): staging adds its own channel 2, which is absent from the
	// predecessor's retirement report. The addition is deferred, so it has no
	// watermark yet.
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, addChannelRound(t, 1000, 2, jsonChannel()), kv, testBlobs)
	require.NoError(t, err)
	require.NotContains(t, kvHotState(t, kv).validAfterNanoseconds, llotypes.ChannelID(2))

	// Round 3 (ts=2000): channel 2 is now in effect and gets its first watermark.
	seedObs := Observation{ObservationTimestampNanoseconds: 2000}
	seedAOs := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		seedAOs = append(seedAOs, ao(i, mustEncodeObs(t, seedObs)))
	}
	_, err = p.StateTransition(ctx, 3, ocrtypes.AttributedQuery{}, seedAOs, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, uint64(2000), kvHotState(t, kv).validAfterNanoseconds[2])

	// Round 4 (ts=3000): a valid attested predecessor retirement report promotes
	// this instance to production.
	promoObs := promotionObs(3000)
	aos := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		aos = append(aos, ao(i, mustEncodeObs(t, promoObs)))
	}
	_, err = p.StateTransition(ctx, 4, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, string(protocol.LifeCycleStageProduction), string(kv.m[string(keyLifecycle)]))

	// Channel 2 must be reseeded to the promotion round's obs timestamp (3000),
	// NOT keep its carried-forward staging watermark (2000).
	require.Equal(t, uint64(3000), kvHotState(t, kv).validAfterNanoseconds[2],
		"staging-only channel must be treated as new on promotion, not carried forward")
}

func Test_ValidateObservation_Errors(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t) // no predecessor configured
	kv := newMemKV()

	// AttestedPredecessorRetirement present but no predecessor -> error.
	o1 := Observation{ObservationTimestampNanoseconds: 1, AttestedPredecessorRetirement: []byte("x")}
	require.Error(t, p.ValidateObservation(ctx, 2, ocrtypes.AttributedQuery{}, ao(0, mustEncodeObs(t, o1)), kv, nil))

	// Too many channel-definition updates -> error.
	defs := llotypes.ChannelDefinitions{}
	for i := uint32(1); i <= maxObservationChannelUpdates+1; i++ {
		defs[llotypes.ChannelID(i)] = jsonChannel()
	}
	o2 := Observation{ObservationTimestampNanoseconds: 1, UpdateChannelDefinitions: defs}
	require.Error(t, p.ValidateObservation(ctx, 2, ocrtypes.AttributedQuery{}, ao(0, mustEncodeObs(t, o2)), kv, nil))

	// A TimestampedStreamValue whose nested value is not a Decimal -> error.
	o3 := Observation{ObservationTimestampNanoseconds: 1, StreamValues: protocol.StreamValues{
		1: &protocol.TimestampedStreamValue{StreamValue: &protocol.TimestampedStreamValue{StreamValue: protocol.ToDecimal(decimal.NewFromInt(1))}},
	}}
	require.Error(t, p.ValidateObservation(ctx, 2, ocrtypes.AttributedQuery{}, ao(0, mustEncodeObs(t, o3)), kv, nil))
}

func Test_StateTransition_Retirement(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	p.RetirementReportCodec = protocol.CompactRetirementReportCodec{}
	kv := newMemKV()

	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, addChannelRound(t, 1000, 1, jsonChannel()), kv, testBlobs)
	require.NoError(t, err)

	// Round 3: four oracles vote to retire.
	retireObs := Observation{ObservationTimestampNanoseconds: 2000, ShouldRetire: true}
	retireAOs := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		retireAOs = append(retireAOs, ao(i, mustEncodeObs(t, retireObs)))
	}
	prec, err := p.StateTransition(ctx, 3, ocrtypes.AttributedQuery{}, retireAOs, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, string(protocol.LifeCycleStageRetired), string(kv.m[string(keyLifecycle)]))

	// Reports emits a retirement report (and nothing else, since we're retired).
	reports, err := p.Reports(ctx, 3, prec)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	require.Equal(t, llotypes.ReportFormatRetirement, reports[0].ReportWithInfo.Info.ReportFormat)
	require.Equal(t, protocol.LifeCycleStageRetired, reports[0].ReportWithInfo.Info.LifeCycleStage)
}

// Test_StateTransition_RetiredRoundsAreFrozen pins that rounds after the one
// that retires observe nothing, leave the KV state untouched, ignore their
// observations, and emit the same retirement report as the retiring round,
// including on a node that restarted with an empty channel cache.
func Test_StateTransition_RetiredRoundsAreFrozen(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	p.RetirementReportCodec = protocol.CompactRetirementReportCodec{}
	kv := newMemKV()

	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, addChannelRound(t, 1000, 1, jsonChannel()), kv, testBlobs)
	require.NoError(t, err)

	retireObs := Observation{ObservationTimestampNanoseconds: 2000, ShouldRetire: true}
	retireAOs := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		retireAOs = append(retireAOs, ao(i, mustEncodeObs(t, retireObs)))
	}
	prec, err := p.StateTransition(ctx, 3, ocrtypes.AttributedQuery{}, retireAOs, kv, testBlobs)
	require.NoError(t, err)
	reports, err := p.Reports(ctx, 3, prec)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	retirementReport := reports[0].ReportWithInfo.Report
	require.Contains(t, kvHotState(t, kv).validAfterNanoseconds, llotypes.ChannelID(1), "the retiring round settles the channel's watermark")

	frozen := maps.Clone(kv.m)
	restarted := testPlugin(t)
	restarted.RetirementReportCodec = protocol.CompactRetirementReportCodec{}

	for seqNr, plugin := range map[uint64]*Plugin{4: p, 5: restarted} {
		// A retired oracle observes nothing, and accepts any observation.
		obs, err := plugin.Observation(ctx, seqNr, ocrtypes.AttributedQuery{}, kv, nil)
		require.NoError(t, err)
		require.Empty(t, obs)
		for _, raw := range [][]byte{nil, {0xff, 0x00}} {
			require.NoError(t, plugin.ValidateObservation(ctx, seqNr, ocrtypes.AttributedQuery{}, ao(0, raw), kv, testBlobs))
		}

		// Empty observations, and a channel vote with a later timestamp from
		// an oracle on an older build, must both change nothing.
		empty := []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}
		_, err = plugin.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, empty, kv, testBlobs)
		require.NoError(t, err)
		require.Equal(t, frozen, kv.m, "a retired round writes nothing")
		prec, err := plugin.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, addChannelRound(t, 1000*seqNr, 2, jsonChannel()), kv, testBlobs)
		require.NoError(t, err)
		require.Equal(t, frozen, kv.m, "a retired round writes nothing")

		reports, err := plugin.Reports(ctx, seqNr, prec)
		require.NoError(t, err)
		require.Len(t, reports, 1)
		require.Equal(t, llotypes.ReportFormatRetirement, reports[0].ReportWithInfo.Info.ReportFormat)
		require.Equal(t, protocol.LifeCycleStageRetired, reports[0].ReportWithInfo.Info.LifeCycleStage)
		require.Equal(t, retirementReport, reports[0].ReportWithInfo.Report)
	}
}

// Test_StateTransition_RetirementThreshold pins retirement at f+1 votes out of
// the 2f+1 observations a round may carry: f votes must not retire, and
// staging instances never retire on votes.
func Test_StateTransition_RetirementThreshold(t *testing.T) {
	ctx := tests.Context(t)

	// retireRound returns 2f+1 observations, the first votes of which vote to
	// retire.
	retireRound := func(t *testing.T, votes int) []ocrtypes.AttributedObservation {
		aos := make([]ocrtypes.AttributedObservation, 0, 3)
		for i := 0; i < 3; i++ {
			obs := Observation{ObservationTimestampNanoseconds: 2000, ShouldRetire: i < votes}
			aos = append(aos, ao(i, mustEncodeObs(t, obs)))
		}
		return aos
	}

	productionPlugin := func(t *testing.T) (*Plugin, *memKV) {
		p := testPlugin(t)
		kv := newMemKV()
		_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
		require.NoError(t, err)
		return p, kv
	}

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (*Plugin, *memKV)
		votes int
		want  llotypes.LifeCycleStage
	}{
		{"production with f votes", productionPlugin, 1, protocol.LifeCycleStageProduction},
		{"production with f+1 votes", productionPlugin, 2, protocol.LifeCycleStageRetired},
		{"staging with f+1 votes", func(t *testing.T) (*Plugin, *memKV) {
			return stagedPlugin(t, &mockPredecessorRetirementReportCache{})
		}, 2, protocol.LifeCycleStageStaging},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, kv := tc.setup(t)
			require.Equal(t, 1, p.F)
			_, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, retireRound(t, tc.votes), kv, testBlobs)
			require.NoError(t, err)
			require.Equal(t, string(tc.want), string(kv.m[string(keyLifecycle)]))
		})
	}
}

// Test_ValidateObservation_RemoveAddSwapAtBudget pins that the set verified is
// the one the observation advocates: a swap that keeps the definition set
// inside a whole-set budget must validate, even though the committed set plus
// the update alone exceeds it. Ignoring the removals would reject every honest
// observation voting the swap, and with it the round's observation quorum.
func Test_ValidateObservation_RemoveAddSwapAtBudget(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	// streamRangeChannel builds a channel holding n distinct stream IDs starting
	// at first, so the unique-stream-ID budget can be sat exactly on.
	streamRangeChannel := func(first llotypes.StreamID, n int) llotypes.ChannelDefinition {
		streams := make([]llotypes.Stream, 0, n)
		for i := 0; i < n; i++ {
			streams = append(streams, llotypes.Stream{StreamID: first + llotypes.StreamID(i), Aggregator: llotypes.AggregatorMedian})
		}
		return llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: streams}
	}

	half := protocol.MaxObservationStreamValuesLength / 2
	committed := llotypes.ChannelDefinitions{
		1: streamRangeChannel(1, half),
		2: streamRangeChannel(llotypes.StreamID(half)+1, half),
	}
	require.NoError(t, protocol.VerifyChannelDefinitions(p.ReportCodecs, committed), "committed set must sit exactly on the budget")
	require.NoError(t, writeChannelState(kv, 1, committed))

	// Swap channel 2 out for channel 3, which holds as many streams as the one
	// it replaces, so the resulting set is back on the budget, not over it.
	replacement := llotypes.ChannelDefinitions{3: streamRangeChannel(llotypes.StreamID(2*half)+1, half)}
	swap := Observation{
		ObservationTimestampNanoseconds: 1_000,
		RemoveChannelIDs:                map[llotypes.ChannelID]struct{}{2: {}},
		UpdateChannelDefinitions:        replacement,
	}
	require.NoError(t, p.ValidateObservation(ctx, 2, ocrtypes.AttributedQuery{}, ao(0, mustEncodeObs(t, swap)), kv, testBlobs))

	// The same update without the removal vote does exceed the budget, which is
	// what makes the assertion above about the removals and not about slack in
	// the limit.
	addOnly := Observation{ObservationTimestampNanoseconds: 1_000, UpdateChannelDefinitions: replacement}
	require.Error(t, p.ValidateObservation(ctx, 2, ocrtypes.AttributedQuery{}, ao(0, mustEncodeObs(t, addOnly)), kv, testBlobs))
}

// stagedPlugin returns a staging plugin with a predecessor configured, plus its
// bootstrapped KV.
func stagedPlugin(t *testing.T, prrc *mockPredecessorRetirementReportCache) (*Plugin, *memKV) {
	t.Helper()
	ctx := tests.Context(t)
	p := testPlugin(t)
	predecessor := ocrtypes.ConfigDigest{0xAB}
	p.PredecessorConfigDigest = &predecessor
	p.PredecessorRetirementReportCache = prrc
	kv := newMemKV()
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, string(protocol.LifeCycleStageStaging), string(kv.m[string(keyLifecycle)]))
	return p, kv
}

// promotionRoundAOs builds a round of four observations with distinct
// timestamps, all carrying an attested retirement report, of which the first
// voters many vote for the predecessor's signer set. The timestamps are chosen
// so the median moves if the last observation is dropped: kept gives 3000,
// dropped gives 2000.
func promotionRoundAOs(t *testing.T, voters int) []ocrtypes.AttributedObservation {
	t.Helper()
	aos := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		obs := promotionObs(uint64(1000 * (i + 1))) //nolint:gosec // small test constant
		if i >= voters {
			// This node's config poller has not caught up, so it abstains from
			// the signer-set vote but observes everything else as usual.
			obs.PredecessorSigners = nil
		}
		aos = append(aos, ao(i, mustEncodeObs(t, obs)))
	}
	return aos
}

// Test_StateTransition_PredecessorConfigAgreedAndUsedSameRound covers
// the signer set needed to verify an attested retirement report being agreed by
// vote rather than read from the node-local cache, within the round that
// carries the report, so the handover costs no extra round.
func Test_StateTransition_PredecessorConfigAgreedAndUsedSameRound(t *testing.T) {
	ctx := tests.Context(t)
	p, kv := stagedPlugin(t, &mockPredecessorRetirementReportCache{
		report: protocol.RetirementReport{ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{1: 500}},
	})

	_, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, promotionRoundAOs(t, 4), kv, testBlobs)
	require.NoError(t, err)

	require.Equal(t, string(protocol.LifeCycleStageProduction), string(kv.m[string(keyLifecycle)]))
}

// Test_StateTransition_LaggingPollersDoNotFork is the finding itself: nodes
// whose config poller has not stored the predecessor config cannot verify
// locally. Their observations must still count in full, and the round must
// produce the same state as one where every node was caught up, since f+1
// voters are enough to agree on the signer set.
func Test_StateTransition_LaggingPollersDoNotFork(t *testing.T) {
	ctx := tests.Context(t)
	report := protocol.RetirementReport{ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{1: 500}}

	pAll, kvAll := stagedPlugin(t, &mockPredecessorRetirementReportCache{report: report})
	precursorAll, err := pAll.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, promotionRoundAOs(t, 4), kvAll, testBlobs)
	require.NoError(t, err)

	// Only f+1 = 2 of the 4 nodes had the config; the other two abstained.
	pLagging, kvLagging := stagedPlugin(t, &mockPredecessorRetirementReportCache{report: report})
	precursorLagging, err := pLagging.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, promotionRoundAOs(t, 2), kvLagging, testBlobs)
	require.NoError(t, err)

	require.Equal(t, precursorAll, precursorLagging, "a lagging poller must not change the state transition")
	require.Equal(t, string(protocol.LifeCycleStageProduction), string(kvLagging.m[string(keyLifecycle)]))

	// The abstaining nodes' observations still counted: the median timestamp is
	// over all four, not just the two that voted.
	out, err := decodePrecursor(precursorLagging)
	require.NoError(t, err)
	require.Equal(t, uint64(3000), out.ObservationTimestampNanoseconds)
}

// Test_StateTransition_PredecessorConfigNeedsQuorum checks the vote threshold:
// a single voter is not enough to elect a signer set, so no report is verified
// and the instance stays in staging. The round itself still completes.
func Test_StateTransition_PredecessorConfigNeedsQuorum(t *testing.T) {
	ctx := tests.Context(t)
	p, kv := stagedPlugin(t, &mockPredecessorRetirementReportCache{
		report: protocol.RetirementReport{ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{1: 500}},
	})

	precursor, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, promotionRoundAOs(t, 1), kv, testBlobs)
	require.NoError(t, err)

	require.Equal(t, string(protocol.LifeCycleStageStaging), string(kv.m[string(keyLifecycle)]))

	out, err := decodePrecursor(precursor)
	require.NoError(t, err)
	require.Equal(t, uint64(3000), out.ObservationTimestampNanoseconds)
}

// Test_StateTransition_PredecessorConfigAgreementIsPerRound guards the forgery
// path: agreement is scoped to the round that uses it and nothing carries over,
// so a coalition of f can never build on an earlier round to install a signer
// set of its own and attest a handover that never happened.
func Test_StateTransition_PredecessorConfigAgreementIsPerRound(t *testing.T) {
	ctx := tests.Context(t)
	p, kv := stagedPlugin(t, &mockPredecessorRetirementReportCache{verifyErr: errors.New("Verify failed; not enough valid signatures")})

	// Round 2 reaches quorum on the real signer set but its retirement report
	// fails verification, so the instance stays in staging and the agreement is
	// discarded. A signer set is only valid alongside a report, so the vote
	// cannot be cast on its own.
	votesOnly := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := range 4 {
		votesOnly = append(votesOnly, ao(i, mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1000, AttestedPredecessorRetirement: []byte("attested"), PredecessorSigners: testPredecessorSigners})))
	}
	_, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, votesOnly, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, string(protocol.LifeCycleStageStaging), string(kv.m[string(keyLifecycle)]))

	// Round 3: a single byzantine oracle presents its own signer set and a
	// report attested by it. One vote is not more than f, and round 2 left
	// nothing behind to lean on, so nothing is elected and nothing is verified.
	attacker := [][]byte{{0xFF}, {0xFE}}
	forged := make([]ocrtypes.AttributedObservation, 0, 4)
	for i := 0; i < 4; i++ {
		obs := Observation{ObservationTimestampNanoseconds: 2000}
		if i == 0 {
			obs.AttestedPredecessorRetirement = []byte("attested")
			obs.PredecessorSigners = attacker
		}
		forged = append(forged, ao(i, mustEncodeObs(t, obs)))
	}
	_, err = p.StateTransition(ctx, 3, ocrtypes.AttributedQuery{}, forged, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, string(protocol.LifeCycleStageStaging), string(kv.m[string(keyLifecycle)]),
		"a coalition of f must not promote the instance")
}

// Test_StateTransition_InvalidRetirementReport_KeepsObservation covers the
// verification against the agreed signer set fails identically on every oracle,
// so only the retirement report is ignored: the observation's timestamp,
// votes and stream values still count. Otherwise one malformed field would
// silently remove an oracle from the round.
func Test_StateTransition_InvalidRetirementReport_KeepsObservation(t *testing.T) {
	ctx := tests.Context(t)
	p, kv := stagedPlugin(t, &mockPredecessorRetirementReportCache{verifyErr: errors.New("Verify failed; not enough valid signatures")})

	precursor, err := p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, promotionRoundAOs(t, 4), kv, testBlobs)
	require.NoError(t, err, "a deterministic verification failure must not fail the round")
	require.Equal(t, string(protocol.LifeCycleStageStaging), string(kv.m[string(keyLifecycle)]),
		"an unverifiable retirement report must not promote")

	// Every observation still counted: the median is over all four timestamps.
	out, err := decodePrecursor(precursor)
	require.NoError(t, err)
	require.Equal(t, uint64(3000), out.ObservationTimestampNanoseconds)
}

// Test_Observation_PredecessorConfigVote covers the observation side: a staging
// node votes its local signer set alongside an attested retirement report,
// abstains when its poller has nothing, and never votes without a report to
// verify.
func Test_Observation_PredecessorConfigVote(t *testing.T) {
	ctx := tests.Context(t)

	// Observation reads the node-local caches; the vote is the only one under
	// test, so the rest just answer.
	stagedObserver := func(t *testing.T, prrc *mockPredecessorRetirementReportCache) (*Plugin, *memKV) {
		t.Helper()
		p, kv := stagedPlugin(t, prrc)
		p.ShouldRetireCache = &mockShouldRetireCache{}
		p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: llotypes.ChannelDefinitions{}}
		return p, kv
	}

	observe := func(t *testing.T, p *Plugin, kv *memKV) Observation {
		t.Helper()
		obsBytes, err := p.Observation(ctx, 2, ocrtypes.AttributedQuery{}, kv, nil)
		require.NoError(t, err)
		obs, err := fetchBlobsAndDecodeObservation(ctx, obsBytes, testBlobs, nil)
		require.NoError(t, err)
		return obs
	}

	t.Run("votes alongside an attested retirement report", func(t *testing.T) {
		p, kv := stagedObserver(t, &mockPredecessorRetirementReportCache{})
		require.Equal(t, testPredecessorSigners, observe(t, p, kv).PredecessorSigners)
	})

	t.Run("abstains when the poller has not caught up", func(t *testing.T) {
		p, kv := stagedObserver(t, &mockPredecessorRetirementReportCache{noLocalConfig: true})
		obs := observe(t, p, kv)
		require.NotEmpty(t, obs.AttestedPredecessorRetirement, "a lagging poller must not drop the report")
		require.Empty(t, obs.PredecessorSigners)
	})

	t.Run("does not vote without a report to verify", func(t *testing.T) {
		p, kv := stagedObserver(t, &mockPredecessorRetirementReportCache{err: errors.New("no attested retirement report yet")})
		obs := observe(t, p, kv)
		require.Empty(t, obs.AttestedPredecessorRetirement)
		require.Empty(t, obs.PredecessorSigners, "the signer set is dead weight without a report")
	})

	// A local entry that peers would reject must be left out, not broadcast,
	// or every peer drops this node's whole observation.
	for name, prrc := range map[string]*mockPredecessorRetirementReportCache{
		"empty signer key":     {signers: [][]byte{{0x01}, {}, {0x03}, {0x04}}},
		"oversized signer key": {signers: [][]byte{{0x01}, make([]byte, protocol.MaxPredecessorSignerBytes+1), {0x03}, {0x04}}},
		"f out of range":       {f: uint8(len(testPredecessorSigners))},
	} {
		t.Run("abstains on a local config peers would reject: "+name, func(t *testing.T) {
			p, kv := stagedObserver(t, prrc)
			obs := observe(t, p, kv)
			require.NotEmpty(t, obs.AttestedPredecessorRetirement)
			require.Empty(t, obs.PredecessorSigners)
			require.Zero(t, obs.PredecessorF)
		})
	}

	t.Run("omits a local report peers would reject", func(t *testing.T) {
		p, kv := stagedObserver(t, &mockPredecessorRetirementReportCache{attested: make([]byte, protocol.MaxAttestedRetirementReportBytes+1)})
		obs := observe(t, p, kv)
		require.Empty(t, obs.AttestedPredecessorRetirement)
		require.Empty(t, obs.PredecessorSigners)
	})
}

// Test_EncodeObservation_IsDeterministic covers the encoder builds repeated fields
// and proto maps from Go maps, so without deterministic marshaling two oracles could
// produce different bytes for the same logical observation.
// Nothing compares observation bytes today and this keeps a future path that does from being silently wrong.
func Test_EncodeObservation_IsDeterministic(t *testing.T) {
	obs := Observation{
		ObservationTimestampNanoseconds: 1234,
		AttestedPredecessorRetirement:   []byte("attested"),
		PredecessorSigners:              testPredecessorSigners,
		PredecessorF:                    1,
		RemoveChannelIDs:                map[llotypes.ChannelID]struct{}{7: {}, 1: {}, 4: {}, 2: {}, 9: {}},
		UpdateChannelDefinitions: llotypes.ChannelDefinitions{
			5: jsonChannel(), 3: jsonChannel(), 8: jsonChannel(), 1: jsonChannel(),
		},
		SupportedReportFormats: testSupportedReportFormats,
	}

	want, err := encodeObservation(obs, [][]byte{[]byte("handle")})
	require.NoError(t, err)
	for range 64 {
		got, err := encodeObservation(obs, [][]byte{[]byte("handle")})
		require.NoError(t, err)
		require.Equal(t, want, got, "the same logical observation must encode to the same bytes")
	}
}

// Test_MarshalStreamValues_IsDeterministic pins the same property for the blob
// payload, which is content-addressed: the same values must hash to the same
// handle on every oracle, or the round's fetch memo cannot dedupe.
func Test_MarshalStreamValues_IsDeterministic(t *testing.T) {
	sv := protocol.StreamValues{}
	for id := llotypes.StreamID(1); id <= 32; id++ {
		sv[id] = protocol.ToDecimal(decimal.NewFromInt(int64(id)))
	}

	want, err := marshalStreamValues(sv, 1, 0)
	require.NoError(t, err)
	require.NotEmpty(t, want)
	for range 64 {
		got, err := marshalStreamValues(sv, 1, 0)
		require.NoError(t, err)
		require.Equal(t, want, got, "the same stream values must marshal to the same payload")
	}
}

// Test_Observation_RemovesOnlyTombstones covers that a channel missing from
// the desired set is voted out only when it is a committed tombstone, which is
// how the onchain cache reaps it. A live channel missing from a partial or
// empty set is kept.
func Test_Observation_RemovesOnlyTombstones(t *testing.T) {
	ctx := tests.Context(t)

	live := jsonChannel()
	tombstoned := jsonChannel()
	tombstoned.Tombstone = true

	// observeRemovals commits defs, then asks what the node votes to remove
	// once the definitions source returns desired.
	observeRemovals := func(t *testing.T, defs, desired llotypes.ChannelDefinitions) map[llotypes.ChannelID]struct{} {
		t.Helper()
		p := testPlugin(t)
		p.ShouldRetireCache = &mockShouldRetireCache{}
		cdc := &mockChannelDefinitionCache{defs: defs}
		p.ChannelDefinitionCache = cdc
		kv := newMemKV()

		_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
		require.NoError(t, err)
		agree := make([]ocrtypes.AttributedObservation, 0, 4)
		for i := 0; i < 4; i++ {
			agree = append(agree, ao(i, mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1000, UpdateChannelDefinitions: defs})))
		}
		_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, agree, kv, testBlobs)
		require.NoError(t, err)
		require.Len(t, kvChannelDefs(t, kv), len(defs))

		cdc.defs = desired
		obsBytes, err := p.Observation(ctx, 3, ocrtypes.AttributedQuery{}, kv, nil)
		require.NoError(t, err)
		obs, err := fetchBlobsAndDecodeObservation(ctx, obsBytes, testBlobs, nil)
		require.NoError(t, err)
		return obs.RemoveChannelIDs
	}
	empty := llotypes.ChannelDefinitions{}

	t.Run("live channels are never removed by an empty set", func(t *testing.T) {
		require.Empty(t, observeRemovals(t, llotypes.ChannelDefinitions{1: live, 2: live}, empty))
	})

	t.Run("tombstoned channels still are", func(t *testing.T) {
		require.Equal(t,
			map[llotypes.ChannelID]struct{}{2: {}},
			observeRemovals(t, llotypes.ChannelDefinitions{1: live, 2: tombstoned}, empty))
	})

	t.Run("an all-tombstoned set can be reaped to empty", func(t *testing.T) {
		require.Equal(t,
			map[llotypes.ChannelID]struct{}{1: {}, 2: {}},
			observeRemovals(t, llotypes.ChannelDefinitions{1: tombstoned, 2: tombstoned}, empty))
	})

	t.Run("live channels are never removed by a partial set", func(t *testing.T) {
		require.Empty(t, observeRemovals(t,
			llotypes.ChannelDefinitions{1: live, 2: live, 3: live},
			llotypes.ChannelDefinitions{1: live}))
	})

	t.Run("tombstoned channels are removed from a partial set", func(t *testing.T) {
		require.Equal(t,
			map[llotypes.ChannelID]struct{}{3: {}},
			observeRemovals(t,
				llotypes.ChannelDefinitions{1: live, 2: live, 3: tombstoned},
				llotypes.ChannelDefinitions{1: live}))
	})
}

// Test_ApplyChannelVotes_UpdateWinsOverSameRoundRemoval covers polling skew
// across a reap: some oracles read a file that omits a committed tombstone and
// vote to remove it, others read a newer one that reuses the channel ID, and
// both cross the threshold in the same round. The new definition is kept.
func Test_ApplyChannelVotes_UpdateWinsOverSameRoundRemoval(t *testing.T) {
	const f = 1
	tombstoned := jsonChannel()
	tombstoned.Tombstone = true
	readded := jsonChannel()
	readded.Streams = []llotypes.Stream{{StreamID: 200, Aggregator: llotypes.AggregatorMedian}}

	pending := llotypes.ChannelDefinitions{1: jsonChannel(), 2: tombstoned}
	readdedWithID := protocol.ChannelDefinitionWithID{ChannelDefinition: readded, ChannelID: 2}
	h := makeChannelHash(readdedWithID)
	applyChannelVotes(nil, nil, pending,
		map[llotypes.ChannelID]int{2: f + 1},
		map[[32]byte]protocol.ChannelDefinitionWithID{h: readdedWithID},
		map[[32]byte]int{h: f + 1}, f, testSetLimits)

	require.Equal(t, llotypes.ChannelDefinitions{1: jsonChannel(), 2: readded}, pending)
}

// Test_ApplyChannelVotes_ContestedUpdateIsSkipped covers polling skew across
// two publications in quick succession: oracles split between two new
// definitions of the same channel, and both cross the threshold in the same
// round. Definitions carry no version, so neither is applied.
func Test_ApplyChannelVotes_ContestedUpdateIsSkipped(t *testing.T) {
	const f = 1
	withStream := func(id llotypes.StreamID) protocol.ChannelDefinitionWithID {
		cd := jsonChannel()
		cd.Streams = []llotypes.Stream{{StreamID: id, Aggregator: llotypes.AggregatorMedian}}
		return protocol.ChannelDefinitionWithID{ChannelDefinition: cd, ChannelID: 2}
	}
	x, y := withStream(200), withStream(300)
	hx, hy := makeChannelHash(x), makeChannelHash(y)
	updates := map[[32]byte]protocol.ChannelDefinitionWithID{hx: x, hy: y}

	t.Run("both past the threshold leaves the channel unchanged", func(t *testing.T) {
		pending := llotypes.ChannelDefinitions{1: jsonChannel(), 2: jsonChannel()}
		applyChannelVotes(nil, nil, pending, nil, updates, map[[32]byte]int{hx: f + 1, hy: f + 1}, f, testSetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{1: jsonChannel(), 2: jsonChannel()}, pending)
	})

	t.Run("both past the threshold adds nothing", func(t *testing.T) {
		pending := llotypes.ChannelDefinitions{1: jsonChannel()}
		applyChannelVotes(nil, nil, pending, nil, updates, map[[32]byte]int{hx: f + 1, hy: f + 1}, f, testSetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{1: jsonChannel()}, pending)
	})

	t.Run("one past the threshold is applied", func(t *testing.T) {
		pending := llotypes.ChannelDefinitions{1: jsonChannel(), 2: jsonChannel()}
		applyChannelVotes(nil, nil, pending, nil, updates, map[[32]byte]int{hx: f, hy: f + 1}, f, testSetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{1: jsonChannel(), 2: y.ChannelDefinition}, pending)
	})

	t.Run("other channels still apply", func(t *testing.T) {
		other := protocol.ChannelDefinitionWithID{ChannelDefinition: x.ChannelDefinition, ChannelID: 3}
		ho := makeChannelHash(other)
		pending := llotypes.ChannelDefinitions{1: jsonChannel(), 2: jsonChannel()}
		applyChannelVotes(nil, nil, pending, nil,
			map[[32]byte]protocol.ChannelDefinitionWithID{hx: x, hy: y, ho: other},
			map[[32]byte]int{hx: f + 1, hy: f + 1, ho: f + 1}, f, testSetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{1: jsonChannel(), 2: jsonChannel(), 3: x.ChannelDefinition}, pending)
	})

	t.Run("a same round removal still applies", func(t *testing.T) {
		tombstoned := jsonChannel()
		tombstoned.Tombstone = true
		pending := llotypes.ChannelDefinitions{1: jsonChannel(), 2: tombstoned}
		applyChannelVotes(nil, nil, pending, map[llotypes.ChannelID]int{2: f + 1}, updates, map[[32]byte]int{hx: f + 1, hy: f + 1}, f, testSetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{1: jsonChannel()}, pending)
	})
}

// Test_ApplyChannelVotes_KeepsBackfillWithTarget covers votes that pass for
// part of a backfill group: the rest is applied and the backfill keeps a target
// it matches.
func Test_ApplyChannelVotes_KeepsBackfillWithTarget(t *testing.T) {
	const f = 1
	vote := func(id llotypes.ChannelID, cd llotypes.ChannelDefinition) ([32]byte, protocol.ChannelDefinitionWithID) {
		d := protocol.ChannelDefinitionWithID{ChannelDefinition: cd, ChannelID: id}
		return makeChannelHash(d), d
	}
	other := jsonChannel()
	other.Streams = []llotypes.Stream{{StreamID: 300, Aggregator: llotypes.AggregatorMedian}}
	hMove, move := vote(4, backfillOf(2))
	hAdd, add := vote(2, handoverChannel())
	hOther, otherVote := vote(5, other)

	t.Run("a backfill does not move to a target that is not applied", func(t *testing.T) {
		contested := handoverChannel()
		contested.Streams = []llotypes.Stream{{StreamID: 301, Aggregator: llotypes.AggregatorMedian}}
		hContested, contestedVote := vote(2, contested)
		pending := llotypes.ChannelDefinitions{3: handoverChannel(), 4: backfillOf(3)}
		applyChannelVotes(nil, nil, pending, nil,
			map[[32]byte]protocol.ChannelDefinitionWithID{hMove: move, hAdd: add, hContested: contestedVote, hOther: otherVote},
			map[[32]byte]int{hMove: f + 1, hAdd: f + 1, hContested: f + 1, hOther: f + 1}, f, testSetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{3: handoverChannel(), 4: backfillOf(3), 5: other}, pending)
	})

	t.Run("a backfill moves with its new target", func(t *testing.T) {
		pending := llotypes.ChannelDefinitions{3: handoverChannel(), 4: backfillOf(3)}
		applyChannelVotes(nil, nil, pending, nil,
			map[[32]byte]protocol.ChannelDefinitionWithID{hMove: move, hAdd: add},
			map[[32]byte]int{hMove: f + 1, hAdd: f + 1}, f, testSetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{2: handoverChannel(), 3: handoverChannel(), 4: backfillOf(2)}, pending)
	})

	// Oracles on two revisions of the source: some move the backfill to a
	// target, others change that target. Each passes on its own.
	t.Run("a backfill does not move to a target that changed under it", func(t *testing.T) {
		contested := handoverChannel()
		contested.Streams = []llotypes.Stream{{StreamID: 301, Aggregator: llotypes.AggregatorMedian}}
		hContested, contestedVote := vote(2, contested)
		pending := llotypes.ChannelDefinitions{2: handoverChannel(), 3: handoverChannel(), 4: backfillOf(3)}
		applyChannelVotes(nil, nil, pending, nil,
			map[[32]byte]protocol.ChannelDefinitionWithID{hMove: move, hContested: contestedVote, hOther: otherVote},
			map[[32]byte]int{hMove: f + 1, hContested: f + 1, hOther: f + 1}, f, testSetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{2: contested, 3: handoverChannel(), 4: backfillOf(3), 5: other}, pending)
	})

	t.Run("a backfill does not move to a target that became a backfill", func(t *testing.T) {
		hDemote, demote := vote(2, backfillOf(3))
		pending := llotypes.ChannelDefinitions{2: handoverChannel(), 3: handoverChannel(), 4: backfillOf(3)}
		applyChannelVotes(nil, nil, pending, nil,
			map[[32]byte]protocol.ChannelDefinitionWithID{hMove: move, hDemote: demote},
			map[[32]byte]int{hMove: f + 1, hDemote: f + 1}, f, testSetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{2: backfillOf(3), 3: handoverChannel(), 4: backfillOf(3)}, pending)
	})

	// The backfill's change passes; the target change it needs doesn't, as
	// when the oracles that moved both disagree on the target afterwards.
	t.Run("a backfill does not change without the target change it needs", func(t *testing.T) {
		moved := handoverChannel()
		moved.Streams = []llotypes.Stream{{StreamID: 301, Aggregator: llotypes.AggregatorMedian}}
		bf := backfillOf(2)
		bf.Streams = moved.Streams
		bf.Opts = []byte(`{"targetChannelId":2,"observations":{"1":{"301":"1"}}}`)
		hTarget, targetVote := vote(2, moved)
		hBackfill, backfillVote := vote(4, bf)
		pending := llotypes.ChannelDefinitions{2: handoverChannel(), 4: backfillOf(2)}
		applyChannelVotes(nil, nil, pending, nil,
			map[[32]byte]protocol.ChannelDefinitionWithID{hTarget: targetVote, hBackfill: backfillVote},
			map[[32]byte]int{hTarget: f, hBackfill: f + 1}, f, testSetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{2: handoverChannel(), 4: backfillOf(2)}, pending)
	})

	t.Run("the target of a live backfill is not removed", func(t *testing.T) {
		tombstoned := handoverChannel()
		tombstoned.Tombstone = true
		pending := llotypes.ChannelDefinitions{3: tombstoned, 4: backfillOf(3)}
		applyChannelVotes(nil, nil, pending, map[llotypes.ChannelID]int{3: f + 1},
			map[[32]byte]protocol.ChannelDefinitionWithID{hOther: otherVote},
			map[[32]byte]int{hOther: f + 1}, f, testSetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{3: tombstoned, 4: backfillOf(3), 5: other}, pending)
	})
}

// Test_IsReportable_MinReportIntervalDoesNotOverflow
// validAfter is a nanosecond wall-clock timestamp and the offchain config
// bounds DefaultMinReportIntervalNanoseconds only away from zero, so a large
// enough interval used to wrap validAfter+minReportInterval to a small number.
// The cadence comparison then passed for every channel and the interval
// silently stopped gating anything.
func Test_IsReportable_MinReportIntervalDoesNotOverflow(t *testing.T) {
	const validAfter = uint64(1_700_000_000_000_000_000)

	out := precursor{
		LifeCycleStage:                  protocol.LifeCycleStageProduction,
		ObservationTimestampNanoseconds: validAfter + 1,
		ChannelDefinitions:              llotypes.ChannelDefinitions{1: jsonChannel()},
		ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{1: validAfter},
		StreamAggregates: protocol.StreamAggregates{
			100: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))},
		},
	}
	support := map[llotypes.ReportFormat]int{llotypes.ReportFormatJSON: 4}
	gen, err := loadDefinitions(protocol.NewChannelCache(), 1, out.ChannelDefinitions)
	require.NoError(t, err)
	optsCache := gen.Opts()

	// One nanosecond past validAfter, so only the interval can hold it back.
	require.True(t, out.isReportable(1, 1, 1, support, optsCache, nil),
		"a one nanosecond interval must not gate a report one nanosecond late")

	// An interval that overflows the sum must gate, not wrap into passing.
	for _, interval := range []uint64{math.MaxUint64, math.MaxUint64 - validAfter + 1} {
		require.False(t, out.isReportable(1, interval, 1, support, optsCache, nil),
			"interval %d must gate the report, not wrap", interval)
	}

	require.Equal(t, uint64(math.MaxUint64), protocol.SaturatingAdd(validAfter, math.MaxUint64))
	require.Equal(t, uint64(9), protocol.SaturatingAdd(4, 5))
}

// verifyCountingCodec counts how often channel definitions are decoded, which
// the channel analysis cache is there to avoid.
type verifyCountingCodec struct {
	reportcodec.JSONReportCodec
	verifies atomic.Int64
}

func (c *verifyCountingCodec) Verify(cd llotypes.ChannelDefinition) error {
	c.verifies.Add(1)
	return c.JSONReportCodec.Verify(cd)
}

// Test_ValidateObservation_DoesNotEvictChannelAnalysisCache pins that peer
// observations cannot displace what this node cached from its own inputs: more
// distinct updates of one channel than the cache retains leave the committed
// definition cached, and are not cached themselves.
func Test_ValidateObservation_DoesNotEvictChannelAnalysisCache(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	codec := &verifyCountingCodec{}
	p.ReportCodecs = map[llotypes.ReportFormat]protocol.ReportCodec{llotypes.ReportFormatJSON: codec}
	p.ChannelAnalysisCache = protocol.NewChannelAnalysisCache()
	kv := newMemKV()

	committed := llotypes.ChannelDefinitions{1: jsonChannel()}
	require.NoError(t, writeChannelState(kv, 1, committed))
	// What Observation does with the committed set.
	_, err := protocol.UnverifiableChannelIDsWithCache(p.ReportCodecs, committed, p.ChannelAnalysisCache)
	require.NoError(t, err)
	require.Equal(t, int64(1), codec.verifies.Load())

	const updates = 6
	for round := 0; round < 2; round++ {
		for i := 0; i < updates; i++ {
			cd := jsonChannel()
			cd.Streams[0].StreamID = llotypes.StreamID(200 + i) //nolint:gosec // small test constant
			obs := Observation{ObservationTimestampNanoseconds: 1_000, UpdateChannelDefinitions: llotypes.ChannelDefinitions{1: cd}}
			require.NoError(t, p.ValidateObservation(ctx, 2, ocrtypes.AttributedQuery{}, ao(i%4, mustEncodeObs(t, obs)), kv, testBlobs))
		}
	}
	require.Equal(t, int64(1+2*updates), codec.verifies.Load(), "peer updates must not be cached")

	require.NoError(t, protocol.VerifyChannelDefinitionsWithCache(p.ReportCodecs, committed, p.ChannelAnalysisCache))
	require.Equal(t, int64(1+2*updates), codec.verifies.Load(), "committed definition must still be cached")
}

// Test_Observation_KeepsPendingChannelsAnalyzed checks that channels waiting to
// be voted in stay in the channel analysis cache between rounds, so a node
// with thousands of channels to onboard does not verify all of them every
// round.
func Test_Observation_KeepsPendingChannelsAnalyzed(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	codec := &verifyCountingCodec{}
	p.ReportCodecs = map[llotypes.ReportFormat]protocol.ReportCodec{llotypes.ReportFormatJSON: codec}
	p.ChannelAnalysisCache = protocol.NewChannelAnalysisCache()
	p.ShouldRetireCache = &mockShouldRetireCache{}
	committed := llotypes.ChannelDefinitions{1: jsonChannel()}
	desired := maps.Clone(committed)
	for i := range 3 {
		cd := jsonChannel()
		cd.Streams = []llotypes.Stream{{StreamID: llotypes.StreamID(1000 + i), Aggregator: llotypes.AggregatorMedian}} //nolint:gosec // G115 small constant
		desired[llotypes.ChannelID(2+i)] = cd                                                                          //nolint:gosec // G115 small constant
	}
	p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: desired}
	kv := newMemKV()
	require.NoError(t, writeChannelState(kv, 1, committed))

	_, err := p.Observation(ctx, 2, ocrtypes.AttributedQuery{}, kv, testBlobs)
	require.NoError(t, err)
	first := codec.verifies.Load()
	require.Equal(t, int64(len(desired)), first)
	_, err = p.Observation(ctx, 3, ocrtypes.AttributedQuery{}, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, first, codec.verifies.Load(), "pending channels verified again")

	// A channel the source drops, and that was never committed, is dropped
	// from the cache.
	delete(desired, 4)
	_, err = p.Observation(ctx, 4, ocrtypes.AttributedQuery{}, kv, testBlobs)
	require.NoError(t, err)
	cd := jsonChannel()
	cd.Streams = []llotypes.Stream{{StreamID: 1002, Aggregator: llotypes.AggregatorMedian}}
	desired[4] = cd
	_, err = p.Observation(ctx, 5, ocrtypes.AttributedQuery{}, kv, testBlobs)
	require.NoError(t, err)
	require.Equal(t, first+1, codec.verifies.Load())
}

// Test_Onboarding_VotesInBatches onboards more channels than one observation
// may vote for, through voteOnChannels, ValidateObservation and
// StateTransition. Every round must commit a full batch, so onboarding takes
// ceil(channels / batch) rounds.
func Test_Onboarding_VotesInBatches(t *testing.T) {
	ctx := tests.Context(t)
	const channels = maxObservationChannelUpdates + 88
	desired := make(llotypes.ChannelDefinitions, channels)
	for i := range channels {
		cd := jsonChannel()
		cd.Streams = []llotypes.Stream{{StreamID: llotypes.StreamID(1000 + i), Aggregator: llotypes.AggregatorMedian}} //nolint:gosec // G115 small constant
		desired[llotypes.ChannelID(i+1)] = cd                                                                          //nolint:gosec // G115 small constant
	}
	p := testPlugin(t)
	p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: desired}
	p.ShouldRetireCache = &mockShouldRetireCache{}
	kv := newMemKV()
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, emptyRound(), kv, testBlobs)
	require.NoError(t, err)

	rounds := 0
	for seqNr := uint64(2); len(kvChannelDefs(t, kv)) < channels; seqNr++ {
		require.Less(t, rounds, channels, "onboarding does not converge")
		state, err := loadColdKVState(kv, p.ChannelCache)
		require.NoError(t, err)
		obs := Observation{ObservationTimestampNanoseconds: 1000 * seqNr}
		p.voteOnChannels(&obs, state)
		require.LessOrEqual(t, len(obs.UpdateChannelDefinitions), maxObservationChannelUpdates)
		encoded := mustEncodeObs(t, obs)
		require.NoError(t, p.ValidateObservation(ctx, seqNr, ocrtypes.AttributedQuery{}, ao(0, encoded), kv, testBlobs))
		aos := []ocrtypes.AttributedObservation{ao(0, encoded), ao(1, encoded), ao(2, encoded), ao(3, encoded)}
		_, err = p.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
		require.NoError(t, err)
		rounds++
	}
	require.Equal(t, (channels+maxObservationChannelUpdates-1)/maxObservationChannelUpdates, rounds)
	require.Equal(t, desired, kvChannelDefs(t, kv))
}

// testSetLimits are v31's bounds at the channel cap of v30.
var testSetLimits = protocol.SetLimits{MaxChannels: protocol.MaxOutcomeChannelDefinitionsLength, PackedOpts: true}
