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
// watermark each, without the channel state.
func BenchmarkPrecursor(b *testing.B) {
	const second = uint64(time.Second)
	for _, channels := range []int{2000, 8000} {
		const observedAt = 1_700_000_000 * second
		p := precursor{
			LifeCycleStage:                  "production",
			ObservationTimestampNanoseconds: observedAt,
			ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{},
			StreamAggregates:                protocol.StreamAggregates{},
		}
		for c := range channels {
			p.ValidAfterNanoseconds[llotypes.ChannelID(c+1)] = observedAt - second - uint64(c%7)*1_000_000
		}
		for s := range channels * 5 / 2 {
			p.StreamAggregates[llotypes.StreamID(s+1)] = map[llotypes.Aggregator]protocol.StreamValue{
				llotypes.AggregatorMedian: protocol.ToDecimal(decimal.New(int64(s+1)*1_234_567_891, -8)),
			}
		}
		raw, err := marshalPrecursor(p)
		if err != nil {
			b.Fatal(err)
		}
		framed, err := encodePrecursor(p)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("encode/channels=%d", channels), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := encodePrecursor(p); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(raw)), "rawBytes")
			b.ReportMetric(float64(len(framed)), "framedBytes")
		})
		b.Run(fmt.Sprintf("decode/channels=%d", channels), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := decodePrecursor(framed); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
