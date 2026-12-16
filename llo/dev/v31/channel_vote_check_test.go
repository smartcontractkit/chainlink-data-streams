package llo

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// Test_Onboarding_BackfillTargetBeyondBatch puts a history backfill channel
// last in the first batch and its target channel just after it. Oracles vote
// in channel ID order, so a batch that stopped between the two would vote for
// the backfill without its target. Every peer would reject that vote, and
// onboarding would never finish.
func Test_Onboarding_BackfillTargetBeyondBatch(t *testing.T) {
	ctx := tests.Context(t)
	const batch = protocol.MaxObservationUpdateChannelDefinitionsLength
	desired := make(llotypes.ChannelDefinitions, batch+1)
	for i := 1; i < batch; i++ {
		cd := jsonChannel()
		cd.Streams = []llotypes.Stream{{StreamID: llotypes.StreamID(1000 + i), Aggregator: llotypes.AggregatorMedian}} //nolint:gosec // G115 small constant
		desired[llotypes.ChannelID(i)] = cd                                                                            //nolint:gosec // G115 small constant
	}
	target := llotypes.ChannelID(batch + 1)
	desired[target] = handoverChannel()
	desired[llotypes.ChannelID(batch)] = backfillOf(target)
	p := testPlugin(t)
	p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: desired}
	p.ShouldRetireCache = &mockShouldRetireCache{}
	kv := newMemKV()
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, emptyRound(), kv, testBlobs)
	require.NoError(t, err)

	for seqNr := uint64(2); len(kvChannelDefs(t, kv)) < len(desired); seqNr++ {
		require.Less(t, seqNr, uint64(10), "onboarding does not converge")
		state, err := loadColdKVState(kv, p.ChannelCache)
		require.NoError(t, err)
		obs := Observation{ObservationTimestampNanoseconds: 1000 * seqNr}
		p.voteOnChannels(&obs, state)
		encoded := mustEncodeObs(t, obs)
		require.NoError(t, p.ValidateObservation(ctx, seqNr, ocrtypes.AttributedQuery{}, ao(0, encoded), kv, testBlobs), "round %d", seqNr)
		aos := []ocrtypes.AttributedObservation{ao(0, encoded), ao(1, encoded), ao(2, encoded), ao(3, encoded)}
		_, err = p.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, aos, kv, testBlobs)
		require.NoError(t, err)
	}
	require.Equal(t, desired, kvChannelDefs(t, kv))
}

func backfillOf(target llotypes.ChannelID) llotypes.ChannelDefinition {
	return llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Streams:      handoverChannel().Streams,
		Opts:         []byte(fmt.Sprintf(`{"targetChannelId":%d,"observations":{"1":{"%d":"1"}}}`, target, handoverStreamID)),
	}
}

// Test_CheckChannelVote checks that a vote is rejected only for problems it
// adds to the committed set. Each case goes through ValidateObservation's
// verdict and, where it matters, through what voteOnChannels sends.
func Test_CheckChannelVote(t *testing.T) {
	channel := func(streamID llotypes.StreamID) llotypes.ChannelDefinition {
		return llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatJSON,
			Streams:      []llotypes.Stream{{StreamID: streamID, Aggregator: llotypes.AggregatorMedian}},
		}
	}
	vote := func(t *testing.T, p *Plugin, committed, desired llotypes.ChannelDefinitions) Observation {
		t.Helper()
		p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: desired}
		var obs Observation
		p.voteOnChannels(&obs, &kvState{channelDefinitions: committed})
		return obs
	}

	t.Run("a committed channel this build rejects does not reject other updates", func(t *testing.T) {
		p := testPlugin(t)
		p.ReportCodecs = map[llotypes.ReportFormat]protocol.ReportCodec{
			llotypes.ReportFormatJSON: strictJSONCodec{rejectStream: 999},
		}
		committed := llotypes.ChannelDefinitions{1: channel(999)}
		require.NoError(t, p.channelVoteVerdict(committed, nil, llotypes.ChannelDefinitions{3: channel(300)}))
		require.ErrorContains(t, p.channelVoteVerdict(committed, nil, llotypes.ChannelDefinitions{3: channel(999)}), "this build rejects stream 999")
	})
	t.Run("a committed backfill without its target accepts the target", func(t *testing.T) {
		p := testPlugin(t)
		committed := llotypes.ChannelDefinitions{5: backfillOf(6)}
		require.NoError(t, p.channelVoteVerdict(committed, nil, llotypes.ChannelDefinitions{6: handoverChannel()}))
		require.NoError(t, p.channelVoteVerdict(committed, nil, llotypes.ChannelDefinitions{7: channel(300)}))
	})
	t.Run("an update that breaks a committed channel is rejected and not voted", func(t *testing.T) {
		p := testPlugin(t)
		committed := llotypes.ChannelDefinitions{5: backfillOf(6), 6: handoverChannel()}
		require.ErrorContains(t, p.channelVoteVerdict(committed, nil, llotypes.ChannelDefinitions{6: channel(300)}), "committed channels [5]")
		obs := vote(t, p, committed, llotypes.ChannelDefinitions{5: backfillOf(6), 6: channel(300), 7: channel(301)})
		require.Empty(t, obs.UpdateChannelDefinitions)
	})
	t.Run("a backfill whose target is not in the vote is held back alone", func(t *testing.T) {
		p := testPlugin(t)
		updates, held := verifiableChannelUpdates(p.ReportCodecs, llotypes.ChannelDefinitions{}, nil,
			llotypes.ChannelDefinitions{1: channel(300), 5: backfillOf(6)}, p.ChannelAnalysisCache)
		require.Equal(t, llotypes.ChannelDefinitions{1: channel(300)}, updates)
		require.Equal(t, map[llotypes.ChannelID]struct{}{5: {}}, held)
		require.ErrorContains(t, p.channelVoteVerdict(llotypes.ChannelDefinitions{}, nil, llotypes.ChannelDefinitions{1: channel(300), 5: backfillOf(6)}), "target channel 6 not found")
	})
}
