package llo

import (
	"context"
	"fmt"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/smartcontractkit/libocr/offchainreporting2/types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockShouldRetireCache struct {
	shouldRetire bool
	err          error
}

func (m *mockShouldRetireCache) ShouldRetire(types.ConfigDigest) (bool, error) {
	return m.shouldRetire, m.err
}

type mockChannelDefinitionCache struct {
	definitions llotypes.ChannelDefinitions
}

func (m *mockChannelDefinitionCache) Definitions(previous llotypes.ChannelDefinitions) llotypes.ChannelDefinitions {
	return m.definitions
}

func (m *mockChannelDefinitionCache) Close() error {
	return nil
}

func (m *mockChannelDefinitionCache) HealthReport() map[string]error {
	return nil
}

func (m *mockChannelDefinitionCache) Name() string {
	return "mockChannelDefinitionCache"
}

func (m *mockChannelDefinitionCache) Ready() error {
	return nil
}

func (m *mockChannelDefinitionCache) Start(ctx context.Context) error {
	return nil
}

var _ llotypes.ChannelDefinitionCache = &mockChannelDefinitionCache{}

type mockDataSource struct {
	s   protocol.StreamValues
	err error
}

func (m *mockDataSource) Observe(ctx context.Context, streamValues protocol.StreamValues, opts DSOpts) error {
	for k, v := range m.s {
		streamValues[k] = v
	}
	return m.err
}

func Test_ValidateObservation(t *testing.T) {
	obsCodec, err := NewProtoObservationCodec(logger.Nop(), true)
	require.NoError(t, err)

	p := &Plugin{
		ObservationCodec: obsCodec,
		Config:           Config{true},
	}

	t.Run("SeqNr < 1 is not valid", func(t *testing.T) {
		ctx := tests.Context(t)
		err := p.ValidateObservation(ctx, ocr3types.OutcomeContext{}, types.Query{}, types.AttributedObservation{})
		require.EqualError(t, err, "Invalid SeqNr: 0")
	})
	t.Run("SeqNr == 1 enforces empty observation", func(t *testing.T) {
		ctx := tests.Context(t)
		err := p.ValidateObservation(ctx, ocr3types.OutcomeContext{SeqNr: 1}, types.Query{}, types.AttributedObservation{Observation: []byte{1}})
		require.EqualError(t, err, "Expected empty observation for first round, got: 0x01")
	})
	t.Run("nested stream value on TimestampedStreamValue must be a Decimal", func(t *testing.T) {
		ctx := tests.Context(t)
		obs := Observation{
			StreamValues: map[uint32]protocol.StreamValue{
				1: &protocol.TimestampedStreamValue{
					StreamValue: &protocol.TimestampedStreamValue{
						StreamValue: protocol.ToDecimal(decimal.NewFromInt(1)),
					},
				},
			},
		}

		serializedObs, err := obsCodec.Encode(obs)
		require.NoError(t, err)

		err = p.ValidateObservation(ctx, ocr3types.OutcomeContext{SeqNr: 2}, types.Query{}, types.AttributedObservation{Observation: serializedObs})
		require.EqualError(t, err, "nested stream value on TimestampedStreamValue must be a Decimal, got: TimestampedStreamValue")
	})
	t.Run("rejects a tombstone over MaxStreamsPerChannel", func(t *testing.T) {
		// Baseline verification skips tombstones, so the decoder must reject
		// one before an honest leader proposes it.
		ctx := tests.Context(t)
		obs := Observation{
			UpdateChannelDefinitions: llotypes.ChannelDefinitions{
				7: {ReportFormat: llotypes.ReportFormatJSON, Tombstone: true, Streams: make([]llotypes.Stream, protocol.MaxStreamsPerChannel+1)},
			},
		}
		serializedObs, err := obsCodec.Encode(obs)
		require.NoError(t, err)

		err = p.ValidateObservation(ctx, ocr3types.OutcomeContext{SeqNr: 2}, types.Query{}, types.AttributedObservation{Observation: serializedObs})
		require.ErrorContains(t, err, "ChannelDefinition with ID 7 has too many streams")
	})
}

type mockOnchainConfigCodec struct{}

func (m *mockOnchainConfigCodec) Decode(b []byte) (protocol.OnchainConfig, error) {
	return protocol.OnchainConfig{}, nil
}

func (m *mockOnchainConfigCodec) Encode(protocol.OnchainConfig) ([]byte, error) {
	return nil, nil
}

func Test_NewReportingPlugin_setsValues(t *testing.T) {
	f := &PluginFactory{
		PluginFactoryParams{
			OnchainConfigCodec: &mockOnchainConfigCodec{},
			Logger:             logger.Test(t),
		},
	}
	t.Run("outputs correct plugin info", func(t *testing.T) {
		_, pInfo, err := f.NewReportingPlugin(context.Background(), ocr3types.ReportingPluginConfig{})
		require.NoError(t, err)

		assert.Equal(t, ocr3types.ReportingPluginInfo{Name: "LLO", Limits: ocr3types.ReportingPluginLimits{MaxQueryLength: 0, MaxObservationLength: 1048576, MaxOutcomeLength: 5242880, MaxReportLength: 5242880, MaxReportCount: 2000}}, pInfo)
	})

	t.Run("with empty offchain config", func(t *testing.T) {
		p, _, err := f.NewReportingPlugin(context.Background(), ocr3types.ReportingPluginConfig{})
		require.NoError(t, err)

		assert.Equal(t, uint32(0), p.(*Plugin).ProtocolVersion)
		assert.Equal(t, uint64(0), p.(*Plugin).DefaultMinReportIntervalNanoseconds)
	})

	t.Run("with version 1 offchain config", func(t *testing.T) {
		encodedOffchainConfig, err := protocol.OffchainConfig{
			ProtocolVersion:                     1,
			DefaultMinReportIntervalNanoseconds: 12345,
		}.Encode()
		require.NoError(t, err)
		p, _, err := f.NewReportingPlugin(context.Background(), ocr3types.ReportingPluginConfig{
			OffchainConfig: encodedOffchainConfig,
		})
		require.NoError(t, err)

		assert.Equal(t, uint32(1), p.(*Plugin).ProtocolVersion)
		assert.Equal(t, uint64(12345), p.(*Plugin).DefaultMinReportIntervalNanoseconds)
	})
}

// verifyCountingCodec counts how often a definition is verified.
type verifyCountingCodec struct {
	verifies int
}

func (c *verifyCountingCodec) Encode(protocol.Report, llotypes.ChannelDefinition, *protocol.OptsCache) ([]byte, error) {
	return nil, nil
}

func (c *verifyCountingCodec) Verify(llotypes.ChannelDefinition) error {
	c.verifies++
	return nil
}

// ValidateObservation reads what Observation recorded in ChannelAnalysisCache,
// and never records the definitions peers propose.
func Test_ValidateObservation_ChannelAnalysisCache(t *testing.T) {
	ctx := tests.Context(t)
	def := func(streamID llotypes.StreamID) llotypes.ChannelDefinition {
		return llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatJSON,
			Streams:      []llotypes.Stream{{StreamID: streamID, Aggregator: llotypes.AggregatorMedian}},
		}
	}
	committed := llotypes.ChannelDefinitions{1: def(1)}
	desired := llotypes.ChannelDefinitions{1: def(1), 2: def(2)}

	obsCodec, err := NewProtoObservationCodec(logger.Nop(), true)
	require.NoError(t, err)
	codec := &verifyCountingCodec{}
	p := &Plugin{
		Config:                 Config{true},
		OutcomeCodec:           protoOutcomeCodecV1{},
		ShouldRetireCache:      &mockShouldRetireCache{},
		ChannelDefinitionCache: &mockChannelDefinitionCache{definitions: desired},
		Logger:                 logger.Test(t),
		ObservationCodec:       obsCodec,
		DataSource:             &mockDataSource{},
		ReportCodecs:           map[llotypes.ReportFormat]protocol.ReportCodec{llotypes.ReportFormatJSON: codec},
		ChannelAnalysisCache:   protocol.NewChannelAnalysisCache(),
	}

	previousOutcome, err := p.OutcomeCodec.Encode(Outcome{
		LifeCycleStage:     protocol.LifeCycleStageProduction,
		ChannelDefinitions: committed,
	})
	require.NoError(t, err)
	outctx := ocr3types.OutcomeContext{SeqNr: 2, PreviousOutcome: previousOutcome}

	obs, err := p.Observation(ctx, outctx, types.Query{})
	require.NoError(t, err)
	require.Equal(t, 2, codec.verifies, "Observation verifies the committed and the added channel once each")

	err = p.ValidateObservation(ctx, outctx, types.Query{}, types.AttributedObservation{Observation: obs})
	require.NoError(t, err)
	require.Equal(t, 2, codec.verifies, "the merged set is served from the cache")

	peerObs, err := obsCodec.Encode(Observation{UpdateChannelDefinitions: llotypes.ChannelDefinitions{3: def(3)}})
	require.NoError(t, err)
	for range 2 {
		err = p.ValidateObservation(ctx, outctx, types.Query{}, types.AttributedObservation{Observation: peerObs})
		require.NoError(t, err)
	}
	require.Equal(t, 4, codec.verifies, "a peer-proposed definition is verified every time and never recorded")
}

func Test_withoutSigningSchemes(t *testing.T) {
	streams := []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}}
	plain := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked, Streams: streams}
	merkle := plain
	merkle.SigningScheme = llotypes.SigningSchemeMerkle

	committed := llotypes.ChannelDefinitions{1: plain, 2: plain}

	got, unsupported := withoutSigningSchemes(committed, committed)
	assert.Equal(t, committed, got)
	assert.Empty(t, unsupported)

	// A committed channel switched to a scheme keeps its committed
	// definition, and a new channel with a scheme is left out.
	expected := llotypes.ChannelDefinitions{1: plain, 2: merkle, 3: merkle}
	got, unsupported = withoutSigningSchemes(committed, expected)
	assert.Equal(t, llotypes.ChannelDefinitions{1: plain, 2: plain}, got)
	assert.Equal(t, []llotypes.ChannelID{2, 3}, unsupported)
	assert.Equal(t, merkle, expected[2], "the input must not be modified")

	// A backfill channel follows a target that is reverted or left out.
	backfill := func(target llotypes.ChannelID) llotypes.ChannelDefinition {
		return llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatHistoryBackfill,
			Streams:      streams,
			Opts:         llotypes.ChannelOpts(fmt.Sprintf(`{"targetChannelId":%d,"observations":{"1":{"1":"1"}}}`, target)),
		}
	}
	// Reverting 3 restores its dependency on 1, which must stay live.
	committed = llotypes.ChannelDefinitions{1: plain, 3: backfill(1)}
	expected = llotypes.ChannelDefinitions{1: backfill(5), 2: merkle, 3: backfill(2), 4: plain, 5: plain}
	got, unsupported = withoutSigningSchemes(committed, expected)
	assert.Equal(t, llotypes.ChannelDefinitions{1: plain, 3: backfill(1), 4: plain, 5: plain}, got)
	assert.Equal(t, []llotypes.ChannelID{1, 2, 3}, unsupported)

	committed = llotypes.ChannelDefinitions{1: plain, 2: plain, 4: backfill(2)}
	expected = llotypes.ChannelDefinitions{1: plain, 2: merkle, 3: merkle, 4: backfill(1), 5: backfill(3), 6: backfill(1)}
	got, unsupported = withoutSigningSchemes(committed, expected)
	assert.Equal(t, llotypes.ChannelDefinitions{1: plain, 2: plain, 4: backfill(1), 6: backfill(1)}, got)
	assert.Equal(t, []llotypes.ChannelID{2, 3, 5}, unsupported)

	// An unchanged backfill still matches its reverted target.
	expected = llotypes.ChannelDefinitions{1: plain, 2: merkle, 4: backfill(2)}
	got, unsupported = withoutSigningSchemes(committed, expected)
	assert.Equal(t, committed, got)
	assert.Equal(t, []llotypes.ChannelID{2}, unsupported)

	// A tombstone keeps its place with the scheme dropped, so v30 can retire
	// a channel that v31 signs in a bundle.
	tombstone := merkle
	tombstone.Tombstone = true
	plainTombstone := plain
	plainTombstone.Tombstone = true
	committed = llotypes.ChannelDefinitions{1: plain, 2: plain}
	expected = llotypes.ChannelDefinitions{1: plain, 2: tombstone}
	got, unsupported = withoutSigningSchemes(committed, expected)
	assert.Equal(t, llotypes.ChannelDefinitions{1: plain, 2: plainTombstone}, got)
	assert.Empty(t, unsupported)
	assert.Equal(t, tombstone, expected[2], "the input must not be modified")

	// A channel committed with its scheme stays in the set, and a backfill
	// that targets it stays valid. Nothing is left out or reported.
	committed = llotypes.ChannelDefinitions{1: plain, 2: merkle, 4: backfill(2)}
	expected = llotypes.ChannelDefinitions{1: plain, 2: merkle, 4: backfill(2), 5: plain}
	got, unsupported = withoutSigningSchemes(committed, expected)
	assert.Equal(t, expected, got)
	assert.Empty(t, unsupported)

	// A change to such a channel is not voted for: it keeps what is committed.
	other := merkle
	other.Streams = []llotypes.Stream{{StreamID: 9, Aggregator: llotypes.AggregatorMedian}}
	expected = llotypes.ChannelDefinitions{1: plain, 2: other, 4: backfill(2), 5: plain}
	got, unsupported = withoutSigningSchemes(committed, expected)
	assert.Equal(t, llotypes.ChannelDefinitions{1: plain, 2: merkle, 4: backfill(2), 5: plain}, got)
	assert.Equal(t, []llotypes.ChannelID{2}, unsupported)
}

// A channel committed with a signing scheme, and a backfill that targets it,
// must not stop v30 from voting for an unrelated new channel, and v30 must not
// vote to remove either of them.
func Test_Observation_CommittedSigningSchemeKeepsVoting(t *testing.T) {
	streams := []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}}
	plain := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatEVMPremiumLegacy, Streams: streams}
	merkle := plain
	merkle.SigningScheme = llotypes.SigningSchemeMerkle
	backfill := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Streams:      streams,
		Opts:         llotypes.ChannelOpts(`{"targetChannelId":2,"observations":{"100":{"1":"1"}}}`),
	}
	committed := llotypes.ChannelDefinitions{1: plain, 2: merkle, 4: backfill}

	obsCodec, err := NewProtoObservationCodec(logger.Nop(), true)
	require.NoError(t, err)
	codec := &verifyCountingCodec{}
	p := &Plugin{
		Config:            Config{true},
		OutcomeCodec:      protoOutcomeCodecV1{},
		ShouldRetireCache: &mockShouldRetireCache{},
		ChannelDefinitionCache: &mockChannelDefinitionCache{definitions: llotypes.ChannelDefinitions{
			1: plain, 2: merkle, 4: backfill, 5: plain,
		}},
		Logger:               logger.Test(t),
		ObservationCodec:     obsCodec,
		DataSource:           &mockDataSource{},
		ReportCodecs:         map[llotypes.ReportFormat]protocol.ReportCodec{llotypes.ReportFormatEVMPremiumLegacy: codec},
		ChannelAnalysisCache: protocol.NewChannelAnalysisCache(),
	}
	previousOutcome, err := p.OutcomeCodec.Encode(Outcome{
		LifeCycleStage:     protocol.LifeCycleStageProduction,
		ChannelDefinitions: committed,
	})
	require.NoError(t, err)

	raw, err := p.Observation(tests.Context(t), ocr3types.OutcomeContext{SeqNr: 2, PreviousOutcome: previousOutcome}, nil)
	require.NoError(t, err)
	obs, err := p.ObservationCodec.Decode(raw)
	require.NoError(t, err)

	assert.Equal(t, llotypes.ChannelDefinitions{5: plain}, obs.UpdateChannelDefinitions)
	assert.Empty(t, obs.RemoveChannelIDs)
}

// Leaving out a channel with a scheme can restore a backfill to a committed
// target that the set changes. The target's change is held too, or the set
// fails admission and no channel gets a vote, unrelated ones included.
func Test_withoutSigningSchemes_HoldsTargetOfRestoredBackfill(t *testing.T) {
	stream := func(id llotypes.StreamID) []llotypes.Stream {
		return []llotypes.Stream{{StreamID: id, Aggregator: llotypes.AggregatorMedian}}
	}
	live := func(id llotypes.StreamID) llotypes.ChannelDefinition {
		return llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatEVMPremiumLegacy, Streams: stream(id)}
	}
	backfill := func(target llotypes.ChannelID, id llotypes.StreamID) llotypes.ChannelDefinition {
		return llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatHistoryBackfill,
			Streams:      stream(id),
			Opts:         llotypes.ChannelOpts(fmt.Sprintf(`{"targetChannelId":%d,"observations":{"1":{"%d":"1"}}}`, target, id)),
		}
	}
	merkle := live(100)
	merkle.SigningScheme = llotypes.SigningSchemeMerkle

	committed := llotypes.ChannelDefinitions{1: live(100), 3: backfill(1, 100)}
	expected := llotypes.ChannelDefinitions{1: live(101), 2: merkle, 3: backfill(2, 100), 4: live(102)}
	got, unsupported := withoutSigningSchemes(committed, expected)
	assert.Equal(t, llotypes.ChannelDefinitions{1: live(100), 3: backfill(1, 100), 4: live(102)}, got)
	assert.Equal(t, []llotypes.ChannelID{1, 2, 3}, unsupported)
	require.NoError(t, protocol.ValidateHistoryBackfillAgainstDefinitions(got[3], got, 0))
}

// A backfill tombstoned in the same change that gives its target a scheme
// stays a tombstone.
func Test_withoutSigningSchemes_KeepsTombstonedBackfill(t *testing.T) {
	streams := []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}}
	live := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatEVMPremiumLegacy, Streams: streams}
	merkle := live
	merkle.SigningScheme = llotypes.SigningSchemeMerkle
	backfill := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Streams:      streams,
		Opts:         llotypes.ChannelOpts(`{"targetChannelId":1,"observations":{"1":{"100":"1"}}}`),
	}
	tombstone := backfill
	tombstone.Tombstone = true

	committed := llotypes.ChannelDefinitions{1: live, 3: backfill}
	got, unsupported := withoutSigningSchemes(committed, llotypes.ChannelDefinitions{1: merkle, 3: tombstone})
	assert.Equal(t, llotypes.ChannelDefinitions{1: live, 3: tombstone}, got)
	assert.Equal(t, []llotypes.ChannelID{1}, unsupported)
}
