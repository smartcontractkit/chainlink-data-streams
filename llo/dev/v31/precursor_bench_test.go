package llo

import (
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// BenchmarkPrecursor encodes and decodes the precursor of a round in which
// every channel reports: 2.5 eight-place medians per channel and one
// watermark each, with and without the channel state.
func BenchmarkPrecursor(b *testing.B) {
	const second = uint64(time.Second)
	for _, c := range []struct {
		channels     int
		channelState bool
	}{{2000, false}, {2000, true}, {8000, false}} {
		channels := c.channels
		const observedAt = 1_700_000_000 * second
		p := precursor{
			LifeCycleStage:                  "production",
			ObservationTimestampNanoseconds: observedAt,
			ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{},
			StreamAggregates:                protocol.StreamAggregates{},
		}
		if c.channelState {
			// StateTransition passes on the record it read, as stored.
			cs, err := encodeChannelStateRecord(benchChannelDefinitions(stateTransitionBenchCase{channels: channels, streams: channels * 5 / 2, payloadStreamsPerChannel: 2}))
			if err != nil {
				b.Fatal(err)
			}
			p.ChannelState = cs
		}
		for i := range channels {
			p.ValidAfterNanoseconds[llotypes.ChannelID(i+1)] = observedAt - second - uint64(i%7)*1_000_000
		}
		for s := range channels * 5 / 2 {
			p.StreamAggregates[llotypes.StreamID(s+1)] = map[llotypes.Aggregator]protocol.StreamValue{
				llotypes.AggregatorMedian: protocol.ToDecimal(decimal.New(int64(s+1)*1_234_567_891, -8)),
			}
		}
		channelState, raw, err := marshalPrecursor(p)
		if err != nil {
			b.Fatal(err)
		}
		framed, err := encodePrecursor(p)
		if err != nil {
			b.Fatal(err)
		}
		name := fmt.Sprintf("channels=%d/channelState=%v", channels, c.channelState)
		b.Run("encode/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := encodePrecursor(p); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(channelState)+len(raw)), "rawBytes")
			b.ReportMetric(float64(len(framed)), "framedBytes")
		})
		b.Run("decode/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := decodePrecursor(framed); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
