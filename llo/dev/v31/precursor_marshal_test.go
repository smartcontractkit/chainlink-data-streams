package llo

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// TestMarshalPrecursor_MatchesReference requires marshalPrecursor to produce
// the bytes of the straightforward implementation it replaced, which built
// every message and then sorted them. Precursor bytes are certified, so every
// oracle has to produce the same ones.
func TestMarshalPrecursor_MatchesReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	aggregators := []llotypes.Aggregator{llotypes.AggregatorMedian, llotypes.AggregatorMode, llotypes.AggregatorQuote, llotypes.AggregatorCalculated}
	for range 500 {
		p := precursor{
			LifeCycleStage:                  llotypes.LifeCycleStage("production"),
			ObservationTimestampNanoseconds: rng.Uint64(),
			ChannelState:                    []byte{byte(rng.IntN(256))},
			ChannelStateSeqNr:               rng.Uint64(),
			ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{},
			StreamAggregates:                protocol.StreamAggregates{},
		}
		for range rng.IntN(64) {
			p.ValidAfterNanoseconds[rng.Uint32N(1000)] = rng.Uint64()
		}
		for range rng.IntN(64) {
			sid := rng.Uint32N(1000)
			aggregates := map[llotypes.Aggregator]protocol.StreamValue{}
			for _, i := range rng.Perm(len(aggregators))[:1+rng.IntN(len(aggregators))] {
				d := decimal.New(rng.Int64N(1<<40)-1<<39, -rng.Int32N(18))
				if rng.IntN(3) == 0 {
					aggregates[aggregators[i]] = &protocol.Quote{Bid: d, Benchmark: d.Add(decimal.New(1, -2)), Ask: d.Add(decimal.New(2, -2))}
				} else {
					aggregates[aggregators[i]] = protocol.ToDecimal(d)
				}
			}
			p.StreamAggregates[sid] = aggregates
		}

		want, err := referenceMarshalPrecursor(p)
		require.NoError(t, err)
		got, err := marshalPrecursor(p)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func referenceMarshalPrecursor(p precursor) ([]byte, error) {
	pb := &protocol.LLOPrecursorProto{
		LifeCycleStage:                  string(p.LifeCycleStage),
		ObservationTimestampNanoseconds: p.ObservationTimestampNanoseconds,
		ChannelStateSeqNr:               p.ChannelStateSeqNr,
		ChannelState:                    p.ChannelState,
	}

	if pb.ChannelState == nil && len(p.ChannelDefinitions) > 0 {
		b, err := encodeChannelState(p.ChannelDefinitions)
		if err != nil {
			return nil, err
		}
		pb.ChannelState = b
	}

	if len(p.ValidAfterNanoseconds) > 0 {
		pb.ValidAfterNanoseconds = make([]*protocol.LLOChannelIDAndValidAfterNanosecondsProto, 0, len(p.ValidAfterNanoseconds))
		for id, va := range p.ValidAfterNanoseconds {
			pb.ValidAfterNanoseconds = append(pb.ValidAfterNanoseconds, &protocol.LLOChannelIDAndValidAfterNanosecondsProto{
				ChannelID:             id,
				ValidAfterNanoseconds: va,
			})
		}
		sort.Slice(pb.ValidAfterNanoseconds, func(i, j int) bool {
			return pb.ValidAfterNanoseconds[i].ChannelID < pb.ValidAfterNanoseconds[j].ChannelID
		})
	}

	if len(p.StreamAggregates) > 0 {
		for sid, aggregates := range p.StreamAggregates {
			for agg, v := range aggregates {
				pbSv, err := protocol.StreamValueToProto(v)
				if err != nil {
					return nil, fmt.Errorf("stream %d aggregator %v: %w", sid, agg, err)
				}
				pb.StreamAggregates = append(pb.StreamAggregates, &protocol.LLOStreamAggregate{
					StreamID:    sid,
					StreamValue: pbSv,
					Aggregator:  uint32(agg),
				})
			}
		}
		sort.Slice(pb.StreamAggregates, func(i, j int) bool {
			if pb.StreamAggregates[i].StreamID == pb.StreamAggregates[j].StreamID {
				return pb.StreamAggregates[i].Aggregator < pb.StreamAggregates[j].Aggregator
			}
			return pb.StreamAggregates[i].StreamID < pb.StreamAggregates[j].StreamID
		})
	}

	if len(p.ReportableChannelIDs) > 0 {
		pb.ReportableChannelIDs = make([]uint32, 0, len(p.ReportableChannelIDs))
		for _, id := range p.ReportableChannelIDs {
			// A decoded precursor holds its definitions only encoded, and
			// definitions checks them when Reports resolves them.
			if _, ok := p.ChannelDefinitions[id]; !ok && p.ChannelDefinitions != nil {
				return nil, fmt.Errorf("reportable channel %d has no definition", id)
			}
			pb.ReportableChannelIDs = append(pb.ReportableChannelIDs, id)
		}
		slices.Sort(pb.ReportableChannelIDs)
	}

	b, err := deterministicMarshal.Marshal(pb)
	if err != nil {
		return nil, fmt.Errorf("marshal precursor: %w", err)
	}
	return b, nil
}
