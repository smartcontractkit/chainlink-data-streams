package llo

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// BenchmarkValidateObservation_ChannelVotes measures validating a peer's votes
// to change channels of a committed set, with a warm ChannelAnalysisCache and
// with and without remembered verdicts.
func BenchmarkValidateObservation_ChannelVotes(b *testing.B) {
	ctx := context.Background()
	for _, channels := range []int{500, protocol.MaxOutcomeChannelDefinitionsLength} {
		c := stateTransitionBenchCase{n: 4, f: 1, channels: channels, streams: 3 * channels, payloadStreamsPerChannel: 3}
		committed := benchChannelDefinitions(c)
		for _, votes := range []int{0, 1, protocol.MaxObservationUpdateChannelDefinitionsLength} {
			updates := make(llotypes.ChannelDefinitions, votes)
			for i := range votes {
				id := llotypes.ChannelID(i + 1) //nolint:gosec // G115 small constant
				cd := committed[id]
				cd.Opts = bytes.Replace(cd.Opts, []byte(`"0.32"`), []byte(`"0.33"`), 1)
				updates[id] = cd
			}
			for _, remember := range []bool{false, true} {
				b.Run(fmt.Sprintf("channels=%d/votes=%d/remember=%v", channels, votes, remember), func(b *testing.B) {
					p := benchStateTransitionPlugin(c)
					if remember {
						p.voteVerdicts = newVoteVerdicts()
					}
					p.ChannelAnalysisCache = protocol.NewChannelAnalysisCache()
					// Observation verifies the committed set through the cache
					// every round, so its channels are cached by the time peers'
					// votes are validated.
					_, err := protocol.UnverifiableChannelIDsWithCache(p.ReportCodecs, committed, p.ChannelAnalysisCache)
					require.NoError(b, err)
					kv := newMemKV()
					require.NoError(b, writeChannelState(kv, 3, committed))
					obs, err := encodeObservation(Observation{
						ObservationTimestampNanoseconds: 1,
						UpdateChannelDefinitions:        updates,
						SupportedReportFormats:          testSupportedReportFormats,
					}, nil)
					require.NoError(b, err)
					attributed := ocrtypes.AttributedObservation{Observer: 1, Observation: obs}
					require.NoError(b, p.ValidateObservation(ctx, 4, ocrtypes.AttributedQuery{}, attributed, kv, nil))
					b.ReportAllocs()
					for b.Loop() {
						if err := p.ValidateObservation(ctx, 4, ocrtypes.AttributedQuery{}, attributed, kv, nil); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}
