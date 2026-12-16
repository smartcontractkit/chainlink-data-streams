package llo

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

func Test_Precursor_SigningFamilies_RoundTrip(t *testing.T) {
	b, err := encodePrecursor(precursor{SigningFamilies: []llotypes.ReportFormat{llotypes.ReportFormatEVMMerkle}})
	require.NoError(t, err)
	got, err := decodePrecursor(b)
	require.NoError(t, err)
	assert.Equal(t, []llotypes.ReportFormat{llotypes.ReportFormatEVMMerkle}, got.SigningFamilies)

	raw, err := proto.Marshal(&protocol.LLOPrecursorProto{SigningFamilies: []uint32{9, 9}})
	require.NoError(t, err)
	framed, err := framePrecursor(nil, raw)
	require.NoError(t, err)
	_, err = decodePrecursor(framed)
	require.ErrorContains(t, err, "signing families not strictly ascending")
}

func Test_bundleableFamilies(t *testing.T) {
	support := map[llotypes.ReportFormat]int{
		llotypes.ReportFormatEVMMerkle:            3,
		llotypes.ReportFormatEVMABIEncodeUnpacked: 4,
	}
	// F=1 needs 3 supporters, and only signing families are returned.
	assert.Equal(t, []llotypes.ReportFormat{llotypes.ReportFormatEVMMerkle}, bundleableFamilies(support, 1))
	support[llotypes.ReportFormatEVMMerkle] = 2
	assert.Empty(t, bundleableFamilies(support, 1))
}

func Test_supportVotesForEffectiveFormats_SigningFamily(t *testing.T) {
	votes := map[llotypes.ReportFormat]int{
		llotypes.ReportFormatEVMMerkle:            3,
		llotypes.ReportFormatEVMABIEncodeUnpacked: 4,
		llotypes.ReportFormatJSON:                 4,
	}
	channel := func(scheme llotypes.SigningScheme) llotypes.ChannelDefinitions {
		return llotypes.ChannelDefinitions{1: {
			ReportFormat:  llotypes.ReportFormatEVMABIEncodeUnpacked,
			Streams:       []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}},
			SigningScheme: scheme,
		}}
	}
	// The family counts only while an effective channel bundles into it.
	assert.Equal(t, map[llotypes.ReportFormat]int{llotypes.ReportFormatEVMABIEncodeUnpacked: 4},
		supportVotesForEffectiveFormats(votes, channel(llotypes.SigningSchemeDefault)))
	assert.Equal(t, map[llotypes.ReportFormat]int{llotypes.ReportFormatEVMABIEncodeUnpacked: 4, llotypes.ReportFormatEVMMerkle: 3},
		supportVotesForEffectiveFormats(votes, channel(llotypes.SigningSchemeMerkle)))
}

func Test_StateTransition_SigningFamiliesNeedQuorum(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	kv := newMemKV()

	_, err := p.StateTransition(ctx, 1, types.AttributedQuery{}, []types.AttributedObservation{ao(0, nil), ao(1, nil), ao(2, nil)}, kv, testBlobs)
	require.NoError(t, err)
	require.NoError(t, writeChannelState(kv, 1, llotypes.ChannelDefinitions{
		1: {
			ReportFormat:  llotypes.ReportFormatEVMABIEncodeUnpacked,
			Streams:       []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}},
			SigningScheme: llotypes.SigningSchemeMerkle,
		},
	}))

	family := mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1, SupportedReportFormats: formatSet(llotypes.ReportFormatEVMMerkle)})
	none := mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1, SupportedReportFormats: formatSet()})

	// Two of the 2f+1 = 3 supporters needed: nothing is bundled.
	precBytes, err := p.StateTransition(ctx, 2, types.AttributedQuery{}, []types.AttributedObservation{ao(0, family), ao(1, family), ao(2, none)}, kv, testBlobs)
	require.NoError(t, err)
	prec, err := decodePrecursor(precBytes)
	require.NoError(t, err)
	assert.Empty(t, prec.SigningFamilies)

	// A third oracle advertises the family. Oracle 1 is not observed this
	// round, so its last advertisement still counts.
	precBytes, err = p.StateTransition(ctx, 3, types.AttributedQuery{}, []types.AttributedObservation{ao(0, family), ao(2, family), ao(3, none)}, kv, testBlobs)
	require.NoError(t, err)
	prec, err = decodePrecursor(precBytes)
	require.NoError(t, err)
	assert.Equal(t, []llotypes.ReportFormat{llotypes.ReportFormatEVMMerkle}, prec.SigningFamilies)
}

// evmStub encodes a report as its channel ID, standing in for an EVM codec.
type evmStub struct{}

func (evmStub) Encode(r protocol.Report, _ llotypes.ChannelDefinition, _ *protocol.OptsCache) ([]byte, error) {
	return []byte{byte(r.ChannelID)}, nil
}

func (evmStub) Verify(llotypes.ChannelDefinition) error { return nil }

// Once the oracles that bundle are a quorum, the precursor names the family.
// The rest of the DON, at most f oracles on this build, still signs each
// channel's report on its own, as every oracle did before the scheme was set.
func Test_Reports_SigningFamilySignsEachReport(t *testing.T) {
	p := testPlugin(t)
	p.ReportCodecs = map[llotypes.ReportFormat]protocol.ReportCodec{llotypes.ReportFormatEVMABIEncodeUnpacked: evmStub{}}
	cd := llotypes.ChannelDefinition{
		ReportFormat:  llotypes.ReportFormatEVMABIEncodeUnpacked,
		Streams:       []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}},
		SigningScheme: llotypes.SigningSchemeMerkle,
	}
	prec, err := encodePrecursor(precursor{
		LifeCycleStage:                  llotypes.LifeCycleStage("production"),
		ObservationTimestampNanoseconds: 2_000_000_000,
		ChannelDefinitions:              llotypes.ChannelDefinitions{1: cd, 2: cd},
		ChannelStateSeqNr:               2,
		ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{1: 1_000_000_000, 2: 1_000_000_000},
		StreamAggregates: protocol.StreamAggregates{
			100: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))},
		},
		ReportableChannelIDs: []llotypes.ChannelID{1, 2},
		SigningFamilies:      []llotypes.ReportFormat{llotypes.ReportFormatEVMMerkle},
	})
	require.NoError(t, err)

	reports, err := p.Reports(tests.Context(t), 3, prec)
	require.NoError(t, err)
	var got [][]byte
	for _, r := range reports {
		if r.ReportWithInfo.Info.ReportFormat == llotypes.ReportFormatEVMABIEncodeUnpacked {
			got = append(got, r.ReportWithInfo.Report)
		}
		assert.NotEqual(t, llotypes.ReportFormatEVMMerkle, r.ReportWithInfo.Info.ReportFormat)
	}
	assert.Equal(t, [][]byte{{1}, {2}}, got)
}

// Test_Vote_TombstoneSigningSchemeBounded checks that a tombstone whose signing
// scheme fills the vote's byte budget is inadmissible, and the channels after
// it are still voted.
func Test_Vote_TombstoneSigningSchemeBounded(t *testing.T) {
	p := testPlugin(t)
	channel := func(stream llotypes.StreamID) llotypes.ChannelDefinition {
		return llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: stream, Aggregator: llotypes.AggregatorMedian}}}
	}
	committed := llotypes.ChannelDefinitions{1: channel(100)}
	tombstone := llotypes.ChannelDefinition{Tombstone: true, SigningScheme: llotypes.SigningScheme(strings.Repeat("x", maxObservationUpdateChannelDefinitionsBytes))}
	desired := llotypes.ChannelDefinitions{1: tombstone, 2: channel(200)}
	_, skipped, err := admissibleChannelDefinitions(p.ReportCodecs, committed, desired, nil, p.setLimits())
	require.NoError(t, err)
	require.Equal(t, map[llotypes.ChannelID]struct{}{1: {}}, skipped)
	p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: desired}
	var obs Observation
	p.voteOnChannels(&obs, &kvState{channelDefinitions: committed})
	require.Equal(t, llotypes.ChannelDefinitions{2: channel(200)}, obs.UpdateChannelDefinitions)
}
