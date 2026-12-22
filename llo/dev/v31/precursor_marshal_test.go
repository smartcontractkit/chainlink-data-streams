package llo

import (
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// exactAggregates renders aggregates as exactValues does values.
func exactAggregates(a protocol.StreamAggregates) map[llotypes.StreamID]map[llotypes.Aggregator]string {
	out := make(map[llotypes.StreamID]map[llotypes.Aggregator]string, len(a))
	for sid, byAgg := range a {
		out[sid] = map[llotypes.Aggregator]string{}
		for agg, v := range byAgg {
			out[sid][agg] = exactValues(protocol.StreamValues{0: v})[0]
		}
	}
	return out
}

// viaProto passes every aggregate through the proto encoding the precursor
// used to carry them all in, reporting whether all of them survive it.
func viaProto(a protocol.StreamAggregates) (protocol.StreamAggregates, bool) {
	out := protocol.StreamAggregates{}
	for sid, byAgg := range a {
		out[sid] = map[llotypes.Aggregator]protocol.StreamValue{}
		for agg, v := range byAgg {
			pb, err := protocol.StreamValueToProto(v)
			if err != nil {
				return nil, false
			}
			if out[sid][agg], err = protocol.UnmarshalProtoStreamValue(pb); err != nil {
				return nil, false
			}
		}
	}
	return out, true
}

// requirePrecursorRoundTrip requires p to decode to the aggregates the proto
// encoding carries and to the same watermarks, and to re-encode to the same
// bytes. If the proto encoding rejects an aggregate, p must fail to encode.
func requirePrecursorRoundTrip(t *testing.T, p precursor) {
	t.Helper()
	want, ok := viaProto(p.StreamAggregates)
	b, err := encodePrecursor(p)
	if err == nil {
		var got precursor
		got, err = decodePrecursor(b)
		if err == nil {
			require.True(t, ok, "decoded aggregates the proto encoding rejects: %v", exactAggregates(p.StreamAggregates))
			require.Equal(t, exactAggregates(want), exactAggregates(got.StreamAggregates))
			if len(p.ValidAfterNanoseconds) == 0 {
				require.Empty(t, got.ValidAfterNanoseconds)
			} else {
				require.Equal(t, p.ValidAfterNanoseconds, got.ValidAfterNanoseconds)
			}
			again, err := encodePrecursor(got)
			require.NoError(t, err)
			require.Equal(t, b, again, "a precursor has more than one encoding")
			return
		}
	}
	require.False(t, ok, "rejected aggregates the proto encoding carries: %v", err)
}

func TestPrecursor_AggregatesRoundTrip(t *testing.T) {
	const observedAt = 1_700_000_000_000_000_000
	wide := new(big.Int).Lsh(big.NewInt(1), protocol.MaxDecimalCoefficientBits-1)
	for name, a := range map[string]protocol.StreamAggregates{
		"none": nil,
		"decimals and quotes": {
			1: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.New(-12345, -8)), llotypes.AggregatorMode: protocol.ToDecimal(decimal.New(7, 0))},
			2: {llotypes.AggregatorQuote: &protocol.Quote{Bid: decimal.New(1, 2), Benchmark: decimal.New(15, 1), Ask: decimal.New(2, 2)}},
		},
		// A median can pick a negative zero a faulty peer sent, and the
		// precursor must carry it as it is.
		"negative zero": {
			1: {llotypes.AggregatorMedian: protocol.ToDecimal(negativeZero(-8))},
			2: {llotypes.AggregatorQuote: &protocol.Quote{Bid: negativeZero(0), Benchmark: decimal.New(1, 0), Ask: decimal.New(2, 0)}},
			3: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.New(0, -8))},
		},
		"wide coefficients and extreme exponents": {
			1: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromBigInt(wide, -30))},
			2: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromBigInt(new(big.Int).Neg(wide), protocol.MaxDecimalExponent))},
			3: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.New(1, protocol.MaxDecimalExponent+1))},
		},
		"timestamped": {
			1: {llotypes.AggregatorMode: &protocol.TimestampedStreamValue{ObservedAtNanoseconds: observedAt - 5, StreamValue: protocol.ToDecimal(decimal.New(3, -1))}},
			2: {llotypes.AggregatorMode: &protocol.TimestampedStreamValue{ObservedAtNanoseconds: math.MaxUint64, StreamValue: protocol.ToDecimal(decimal.New(3, -1))}},
			3: {llotypes.AggregatorMode: &protocol.TimestampedStreamValue{ObservedAtNanoseconds: 1, StreamValue: &protocol.Quote{Bid: decimal.New(1, 0), Benchmark: decimal.New(1, 0), Ask: decimal.New(1, 0)}}},
		},
		"nil value": {1: {llotypes.AggregatorMedian: nil}},
	} {
		t.Run(name, func(t *testing.T) {
			requirePrecursorRoundTrip(t, precursor{
				ObservationTimestampNanoseconds: observedAt,
				ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{0: 0, 1: observedAt, 9: observedAt - 1e9, 1 << 31: math.MaxUint64},
				StreamAggregates:                a,
			})
		})
	}
}

// FuzzPrecursorRoundTrip requires the precursor to carry every aggregate the
// proto encoding carried, exactly, and to reject what it rejected.
func FuzzPrecursorRoundTrip(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("\x05\x01\x00\x07\x03\x00\x09\x02\x01\x00\x00\x00\x00\x00\x00\x01\x05\x05\x05\x05"))
	f.Add([]byte("\x18\x40\x01\x01\x10\x05\x05\x05\x09\x02\x02\x03\x40\x40\x40\x40\x40\x40\x40\x40\x02\x40\x00\xff\xff\xff\xff\xff\xff\xff\xff"))
	aggregators := []llotypes.Aggregator{llotypes.AggregatorMedian, llotypes.AggregatorMode, llotypes.AggregatorQuote, llotypes.AggregatorCalculated}
	f.Fuzz(func(t *testing.T, data []byte) {
		src := &fuzzSource{b: data}
		p := precursor{
			ObservationTimestampNanoseconds: src.uint64(),
			ValidAfterNanoseconds:           map[llotypes.ChannelID]uint64{},
			StreamAggregates:                protocol.StreamAggregates{},
		}
		for range src.intn(16) {
			va := src.uint64()
			if src.bool() {
				va = p.ObservationTimestampNanoseconds - uint64(src.uint16())
			}
			p.ValidAfterNanoseconds[llotypes.ChannelID(src.streamID())] = va
		}
		for range src.intn(24) {
			byAgg := map[llotypes.Aggregator]protocol.StreamValue{}
			for range 1 + src.intn(3) {
				byAgg[aggregators[src.intn(len(aggregators))]] = src.streamValue(true)
			}
			p.StreamAggregates[src.streamID()] = byAgg
		}
		requirePrecursorRoundTrip(t, p)
	})
}

func TestDecodePrecursor_RejectsNonCanonical(t *testing.T) {
	const observedAt = 1_000
	median, mode := llotypes.Aggregator(llotypes.AggregatorMedian), llotypes.Aggregator(llotypes.AggregatorMode)
	one := protocol.ToDecimal(decimal.New(1, 0))
	column := func(agg llotypes.Aggregator, ids []llotypes.StreamID, vals ...protocol.StreamValue) *protocol.LLOAggregatorColumnsProto {
		cols, err := buildColumns(ids, vals, observedAt)
		require.NoError(t, err)
		return &protocol.LLOAggregatorColumnsProto{Aggregator: uint32(agg), Columns: cols}
	}
	fallback := func(sid llotypes.StreamID, agg llotypes.Aggregator, v protocol.StreamValue) *protocol.LLOStreamAggregate {
		pb, err := protocol.StreamValueToProto(v)
		require.NoError(t, err)
		return &protocol.LLOStreamAggregate{StreamID: sid, Aggregator: uint32(agg), StreamValue: pb}
	}
	negZero := protocol.ToDecimal(negativeZero(0))
	decode := func(pb *protocol.LLOPrecursorProto) error {
		pb.ObservationTimestampNanoseconds = observedAt
		raw, err := proto.Marshal(pb)
		require.NoError(t, err)
		framed, err := framePrecursor(nil, raw)
		require.NoError(t, err)
		_, err = decodePrecursor(framed)
		return err
	}
	withUnknown := func(m proto.Message) proto.Message {
		// Field 15 as a varint of 1.
		m.ProtoReflect().SetUnknown(protoreflect.RawFields{15 << 3, 1})
		return m
	}

	require.NoError(t, decode(&protocol.LLOPrecursorProto{
		StreamAggregateColumns:  []*protocol.LLOAggregatorColumnsProto{column(median, []llotypes.StreamID{1}, one), column(mode, []llotypes.StreamID{1}, one)},
		StreamAggregates:        []*protocol.LLOStreamAggregate{fallback(1, llotypes.AggregatorQuote, negZero), fallback(2, median, negZero)},
		ValidAfterChannelIDGaps: []uint32{0, 1},
		ValidAfterDeltas:        []int64{0, -1},
	}))

	headerSet := column(median, []llotypes.StreamID{1}, one)
	headerSet.Columns.CycleStartSeqNr = 1
	kindsShort := column(median, []llotypes.StreamID{1, 2}, one, one)
	kindsShort.Columns.Kinds = kindsShort.Columns.Kinds[:1]

	for name, pb := range map[string]*protocol.LLOPrecursorProto{
		"aggregators out of order": {StreamAggregateColumns: []*protocol.LLOAggregatorColumnsProto{column(mode, []llotypes.StreamID{1}, one), column(median, []llotypes.StreamID{2}, one)}},
		"aggregator repeated":      {StreamAggregateColumns: []*protocol.LLOAggregatorColumnsProto{column(median, []llotypes.StreamID{1}, one), column(median, []llotypes.StreamID{2}, one)}},
		"empty column":             {StreamAggregateColumns: []*protocol.LLOAggregatorColumnsProto{column(median, nil)}},
		"column without values":    {StreamAggregateColumns: []*protocol.LLOAggregatorColumnsProto{{Aggregator: uint32(median)}}},
		"column sets blob header":  {StreamAggregateColumns: []*protocol.LLOAggregatorColumnsProto{headerSet}},
		"column kinds short":       {StreamAggregateColumns: []*protocol.LLOAggregatorColumnsProto{kindsShort}},
		"pair in columns and protos": {
			StreamAggregateColumns: []*protocol.LLOAggregatorColumnsProto{column(median, []llotypes.StreamID{1}, one)},
			StreamAggregates:       []*protocol.LLOStreamAggregate{fallback(1, median, negZero)},
		},
		"proto that fits the columns": {StreamAggregates: []*protocol.LLOStreamAggregate{fallback(1, median, one)}},
		"protos out of order":         {StreamAggregates: []*protocol.LLOStreamAggregate{fallback(2, median, negZero), fallback(1, median, negZero)}},
		"protos repeated":             {StreamAggregates: []*protocol.LLOStreamAggregate{fallback(1, median, negZero), fallback(1, median, negZero)}},
		"watermark columns differ":    {ValidAfterChannelIDGaps: []uint32{1, 1}, ValidAfterDeltas: []int64{0}},
		"watermark ids repeat":        {ValidAfterChannelIDGaps: []uint32{1, 0}, ValidAfterDeltas: []int64{0, 0}},
		"watermark id too high":       {ValidAfterChannelIDGaps: []uint32{math.MaxUint32, 1}, ValidAfterDeltas: []int64{0, 0}},
		"unknown field in a column":   {StreamAggregateColumns: []*protocol.LLOAggregatorColumnsProto{withUnknown(column(median, []llotypes.StreamID{1}, one)).(*protocol.LLOAggregatorColumnsProto)}},
		"unknown field in a proto":    {StreamAggregates: []*protocol.LLOStreamAggregate{withUnknown(fallback(1, median, negZero)).(*protocol.LLOStreamAggregate)}},
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, decode(pb))
		})
	}

	t.Run("unknown field", func(t *testing.T) {
		// Field 15 as a varint of 1.
		raw, err := proto.Marshal(&protocol.LLOPrecursorProto{LifeCycleStage: "production"})
		require.NoError(t, err)
		raw = append(raw, 15<<3, 1)
		framed, err := framePrecursor(nil, raw)
		require.NoError(t, err)
		_, err = decodePrecursor(framed)
		require.ErrorContains(t, err, "fields this version does not know")
	})
}

// TestPrecursorDefinitions_CopiesChannelState requires the channel cache to
// keep its own copy of a decoded precursor's channel state. The decoded field
// points into the buffer libocr passed in, and StateTransition writes the
// cached record into later precursors.
func TestPrecursorDefinitions_CopiesChannelState(t *testing.T) {
	b, err := encodePrecursor(goldenPrecursor())
	require.NoError(t, err)
	p, err := decodePrecursor(b)
	require.NoError(t, err)
	want := slices.Clone(p.ChannelState)

	cache := protocol.NewChannelCache()
	gen, err := p.definitions(cache)
	require.NoError(t, err)
	clear(b)
	require.Equal(t, want, gen.Record())
}

// The reported list encodes to the bytes of a precursor whose StreamAggregates
// hold just the reportable channels' values, whichever columns and protos they
// land in.
func TestPrecursor_ReportedEncodesAsMap(t *testing.T) {
	const observedAt = 1_700_000_000_000_000_000
	rng := rand.New(rand.NewPCG(5, 6))
	aggs := []llotypes.Aggregator{llotypes.AggregatorMedian, llotypes.AggregatorMode, llotypes.AggregatorQuote}
	value := func(agg llotypes.Aggregator) protocol.StreamValue {
		switch {
		case agg == llotypes.AggregatorQuote:
			return &protocol.Quote{Bid: decimal.New(rng.Int64N(1e9), -8), Benchmark: decimal.New(rng.Int64N(1e9), -8), Ask: decimal.New(rng.Int64N(1e9), -8)}
		case rng.IntN(20) == 0:
			return protocol.ToDecimal(negativeZero(-8))
		case rng.IntN(20) == 0:
			return protocol.ToDecimal(decimal.New(1, protocol.MaxDecimalExponent+1))
		}
		return protocol.ToDecimal(decimal.New(rng.Int64N(1e12)-5e11, -8))
	}
	for range 50 {
		p := precursor{
			ObservationTimestampNanoseconds: observedAt,
			ChannelDefinitions:              llotypes.ChannelDefinitions{},
			StreamAggregates:                protocol.StreamAggregates{},
		}
		for sid := llotypes.StreamID(1); sid <= 60; sid++ {
			p.StreamAggregates[sid] = map[llotypes.Aggregator]protocol.StreamValue{}
			for _, agg := range aggs {
				if rng.IntN(2) == 0 {
					p.StreamAggregates[sid][agg] = value(agg)
				}
			}
		}
		for cid := llotypes.ChannelID(1); cid <= 40; cid++ {
			cd := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON}
			for range 1 + rng.IntN(3) {
				sid := llotypes.StreamID(1 + rng.IntN(60))
				for agg := range p.StreamAggregates[sid] {
					cd.Streams = append(cd.Streams, llotypes.Stream{StreamID: sid, Aggregator: agg})
					break
				}
			}
			p.ChannelDefinitions[cid] = cd
			if rng.IntN(3) > 0 {
				p.ReportableChannelIDs = append(p.ReportableChannelIDs, cid)
			}
		}

		want := protocol.StreamAggregates{}
		for _, cid := range p.ReportableChannelIDs {
			for _, strm := range p.ChannelDefinitions[cid].Streams {
				if want[strm.StreamID] == nil {
					want[strm.StreamID] = map[llotypes.Aggregator]protocol.StreamValue{}
				}
				want[strm.StreamID][strm.Aggregator] = p.StreamAggregates[strm.StreamID][strm.Aggregator]
			}
		}
		p.reported = p.reportedAggregates(nil)
		p.ChannelDefinitions = nil
		_, got, err := marshalPrecursor(p)
		require.NoError(t, err)

		p.reported = nil
		p.StreamAggregates = want
		_, expected, err := marshalPrecursor(p)
		require.NoError(t, err)
		require.Equal(t, expected, got)
		requirePrecursorRoundTrip(t, p)
	}
}
