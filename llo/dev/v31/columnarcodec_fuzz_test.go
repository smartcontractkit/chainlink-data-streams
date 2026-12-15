package llo

import (
	"maps"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// The two blob codecs must agree on every value set. Either both encode and
// decode it or neither does, and what decodes is what was encoded, scale
// included. Only a hand-made proto blob holds a negative zero. The columnar
// layout cannot write one and writes a zero instead.
func FuzzColumnarMatchesProto(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("\x05\x01\x00\x07\x03\x00\x09\x02\x01\x00\x00\x00\x00\x00\x00\x01"))
	f.Add([]byte("\x18\x40\x01\x01\x10\x05\x05\x05\x09\x02\x02\x03\x40\x40\x40\x40\x40\x40\x40\x40\x02\x40\x00\xff\xff\xff\xff\xff\xff\xff\xff"))
	f.Fuzz(func(t *testing.T, data []byte) {
		src := &fuzzSource{b: data}
		cycle := uint64(0)
		if src.intn(8) != 0 {
			cycle = 1 + src.uint64()>>1
		}
		observedAt := src.uint64()
		sv := src.streamValues(24, true)

		col, colErr := encodeColumnarBlobPayload(sv, cycle, observedAt)
		pb, pbErr := marshalStreamValues(sv, cycle, observedAt)
		var colEntry, pbEntry blobPayloadEntry
		if colErr == nil && col != nil {
			colEntry, colErr = decodeColumnarBlobPayload(col[1:], maxDecompressedBlobPayloadBytes)
		}
		if pbErr == nil && pb != nil {
			pbEntry, pbErr = decodeProtoBlobPayload(pb, maxDecompressedBlobPayloadBytes)
		}
		require.Equal(t, pbErr == nil, colErr == nil, "proto: %v, columnar: %v, values %v", pbErr, colErr, exactValues(sv))
		if colErr != nil {
			return
		}
		require.Equal(t, pb == nil, col == nil)
		if col == nil {
			return
		}

		want := maps.Clone(sv)
		maps.DeleteFunc(want, func(_ llotypes.StreamID, v protocol.StreamValue) bool { return v == nil })
		require.Equal(t, exactValues(want), exactValues(pbEntry.values))
		require.Equal(t, exactValues(withoutNegativeZero(want)), exactValues(colEntry.values))
		require.Equal(t, cycle, colEntry.cycleStartSeqNr)
		require.Equal(t, observedAt, colEntry.observedTimestampNanos)

		typed, err := decodeColumnarBlobPayloadAs(col[1:], maxDecompressedBlobPayloadBytes, true)
		require.NoError(t, err)
		require.Equal(t, exactValues(colEntry.values), exactValues(typed.streamValues()))

		// What decodes encodes to the same bytes.
		again, err := encodeColumnarBlobPayload(colEntry.values, colEntry.cycleStartSeqNr, colEntry.observedTimestampNanos)
		require.NoError(t, err)
		require.Equal(t, col, again)
	})
}

// withoutNegativeZero is sv with every negative zero made zero.
func withoutNegativeZero(sv protocol.StreamValues) protocol.StreamValues {
	fix := func(d decimal.Decimal) decimal.Decimal {
		if d.Sign() == 0 {
			return decimal.New(0, d.Exponent())
		}
		return d
	}
	out := make(protocol.StreamValues, len(sv))
	for id, v := range sv {
		switch v := v.(type) {
		case *protocol.Decimal:
			out[id] = protocol.ToDecimal(fix(v.Decimal()))
		case *protocol.Quote:
			out[id] = &protocol.Quote{Bid: fix(v.Bid), Benchmark: fix(v.Benchmark), Ask: fix(v.Ask)}
		case *protocol.TimestampedStreamValue:
			out[id] = &protocol.TimestampedStreamValue{ObservedAtNanoseconds: v.ObservedAtNanoseconds, StreamValue: protocol.ToDecimal(fix(v.StreamValue.(*protocol.Decimal).Decimal()))}
		default:
			out[id] = v
		}
	}
	return out
}

func BenchmarkColumnarDecode(b *testing.B) {
	payload, err := encodeColumnarBlobPayload(columnarSample(b), 3, 4)
	require.NoError(b, err)
	body := payload[1:]
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		if _, err := decodeColumnarBlobPayload(body, maxDecompressedBlobPayloadBytes); err != nil {
			b.Fatal(err)
		}
	}
}

// Every accepted input must re-encode to the same bytes.
func FuzzColumnarDecodeCanonical(f *testing.F) {
	for _, sv := range []protocol.StreamValues{
		columnarSample(f),
		{1: protocol.ToDecimal(decimal.New(1, 0))},
	} {
		b, err := encodeColumnarBlobPayload(sv, 3, 4)
		require.NoError(f, err)
		f.Add(b[1:])

	}
	f.Fuzz(func(t *testing.T, body []byte) {
		entry, err := decodeColumnarBlobPayloadAs(body, maxDecompressedBlobPayloadBytes, false)

		typed, terr := decodeColumnarBlobPayloadAs(body, maxDecompressedBlobPayloadBytes, true)
		require.Equal(t, err == nil, terr == nil, "%v vs %v", err, terr)
		if err != nil {
			return
		}
		require.Equal(t, exactValues(entry.values), exactValues(typed.streamValues()))

		var again []byte
		if len(entry.values) == 0 {
			// The encoder writes no blob at all for no values.
			return
		}
		again, err = encodeColumnarBlobPayload(entry.values, entry.cycleStartSeqNr, entry.observedTimestampNanos)
		require.NoError(t, err)
		require.Equal(t, body, again[1:], "accepted bytes the encoder does not write")
	})
}
