package llo

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
)

// Test_VoteVerdicts_MatchVerification checks that a remembered verdict is the
// one verification reaches, for a valid and an invalid vote. A vote must be
// verified again once the committed set changes.
func Test_VoteVerdicts_MatchVerification(t *testing.T) {
	ctx := tests.Context(t)
	noStreams := jsonChannel()
	noStreams.Streams = nil
	votes := map[string]Observation{
		"valid":   {ObservationTimestampNanoseconds: 1, UpdateChannelDefinitions: llotypes.ChannelDefinitions{2: jsonChannel()}},
		"invalid": {ObservationTimestampNanoseconds: 1, UpdateChannelDefinitions: llotypes.ChannelDefinitions{2: noStreams}},
	}
	for name, obs := range votes {
		t.Run(name, func(t *testing.T) {
			encoded := mustEncodeObs(t, obs)
			validate := func(p *Plugin, kv *memKV) error {
				return p.ValidateObservation(ctx, 3, ocrtypes.AttributedQuery{}, ao(1, encoded), kv, nil)
			}
			kv := newMemKV()
			require.NoError(t, writeChannelState(kv, 2, llotypes.ChannelDefinitions{1: jsonChannel()}))

			want := validate(testPlugin(t), kv)
			p := testPlugin(t)
			p.voteVerdicts = newVoteVerdicts()
			for range 3 {
				got := validate(p, kv)
				if want == nil {
					require.NoError(t, got)
				} else {
					require.EqualError(t, got, want.Error())
				}
			}
			require.Len(t, p.voteVerdicts.entries, 1)

			// The remembered verdict is what later validations return.
			for k := range p.voteVerdicts.entries {
				p.voteVerdicts.entries[k] = errors.New("remembered")
			}
			require.ErrorContains(t, validate(p, kv), "remembered")

			// The same vote is verified again against a committed set it
			// breaks. Channel 3 backfills channel 2 and needs channel 2's
			// streams to stay.
			target := jsonChannel()
			target.Streams = []llotypes.Stream{{StreamID: 101, Aggregator: llotypes.AggregatorMedian}}
			backfill := llotypes.ChannelDefinition{
				ReportFormat: llotypes.ReportFormatHistoryBackfill,
				Streams:      target.Streams,
				Opts:         []byte(`{"targetChannelId":2,"observations":{"1":{"101":"1"}}}`),
			}
			require.NoError(t, writeChannelState(kv, 5, llotypes.ChannelDefinitions{2: target, 3: backfill}))
			require.ErrorContains(t, validate(p, kv), "committed channels [3] fail verification")
			require.Len(t, p.voteVerdicts.entries, 2)
		})
	}
}

func Test_VoteVerdictKey(t *testing.T) {
	a := jsonChannel()
	b := jsonChannel()
	b.Streams = []llotypes.Stream{{StreamID: 101, Aggregator: llotypes.AggregatorMedian}}
	key := func(seqNr uint64, removals map[llotypes.ChannelID]struct{}, updates llotypes.ChannelDefinitions) voteVerdictKey {
		k, err := voteVerdictKeyFor(seqNr, removals, updates)
		require.NoError(t, err)
		return k
	}
	base := key(7, map[llotypes.ChannelID]struct{}{4: {}, 3: {}}, llotypes.ChannelDefinitions{1: a, 2: b})
	require.Equal(t, base, key(7, map[llotypes.ChannelID]struct{}{3: {}, 4: {}}, llotypes.ChannelDefinitions{2: b, 1: a}))
	require.NotEqual(t, base, key(8, map[llotypes.ChannelID]struct{}{3: {}, 4: {}}, llotypes.ChannelDefinitions{1: a, 2: b}))
	require.NotEqual(t, base, key(7, map[llotypes.ChannelID]struct{}{3: {}}, llotypes.ChannelDefinitions{1: a, 2: b}))
	require.NotEqual(t, base, key(7, map[llotypes.ChannelID]struct{}{3: {}, 4: {}}, llotypes.ChannelDefinitions{1: b, 2: a}))
	// A removal and an update of the same IDs must not collide.
	require.NotEqual(t, key(7, map[llotypes.ChannelID]struct{}{1: {}}, nil), key(7, nil, llotypes.ChannelDefinitions{1: a}))
}

func Test_VoteVerdicts_Bounded(t *testing.T) {
	v := newVoteVerdicts()
	for i := range 2 * voteVerdictsRetained {
		v.put(voteVerdictKey{channelStateSeqNr: uint64(i)}, nil) //nolint:gosec // G115 small constant
	}
	require.Len(t, v.entries, voteVerdictsRetained)
	_, ok := v.get(voteVerdictKey{channelStateSeqNr: 0})
	require.False(t, ok)
	_, ok = v.get(voteVerdictKey{channelStateSeqNr: 2*voteVerdictsRetained - 1})
	require.True(t, ok)
}
