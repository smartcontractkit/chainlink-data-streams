package llo

import (
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

func bigDecimal(t testing.TB, s string, exp int32) decimal.Decimal {
	t.Helper()
	c, ok := new(big.Int).SetString(s, 10)
	require.True(t, ok)
	return decimal.NewFromBigInt(c, exp)
}

func columnarSample(t testing.TB) protocol.StreamValues {
	max192 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), protocol.MaxDecimalCoefficientBits), big.NewInt(1))
	return protocol.StreamValues{
		1:              protocol.ToDecimal(decimal.New(345612345678, -8)),
		2:              protocol.ToDecimal(decimal.New(-7, 0)),
		3:              protocol.ToDecimal(decimal.Zero),
		4:              protocol.ToDecimal(decimal.New(0, -18)), // zero with a scale
		7:              protocol.ToDecimal(decimal.New(100, 2)), // not normalized
		8:              protocol.ToDecimal(decimal.New(math.MaxInt64, -protocol.MaxDecimalExponent)),
		9:              protocol.ToDecimal(decimal.New(math.MinInt64, protocol.MaxDecimalExponent)),
		10:             protocol.ToDecimal(bigDecimal(t, "9223372036854775808", -18)), // just past int64
		11:             protocol.ToDecimal(decimal.NewFromBigInt(new(big.Int).Neg(max192), -30)),
		12:             &protocol.Quote{Bid: decimal.New(9999, -2), Benchmark: decimal.New(10000, -2), Ask: decimal.New(10001, -2)},
		13:             &protocol.Quote{Bid: decimal.NewFromBigInt(max192, 0), Benchmark: decimal.New(-1, -1), Ask: decimal.Zero},
		500:            &protocol.TimestampedStreamValue{ObservedAtNanoseconds: 1_700_000_000_123_000_000, StreamValue: protocol.ToDecimal(decimal.New(42, -1))},
		501:            &protocol.TimestampedStreamValue{ObservedAtNanoseconds: 0, StreamValue: protocol.ToDecimal(decimal.New(1, 0))},
		502:            &protocol.TimestampedStreamValue{ObservedAtNanoseconds: math.MaxUint64, StreamValue: protocol.ToDecimal(decimal.New(-1, 0))},
		math.MaxUint32: protocol.ToDecimal(decimal.New(1, 0)),
		600:            nil, // dropped by both codecs
	}
}

// decodeEitherCodec decodes a framed blob payload as fetchBlobsAndDecodeObservation
// does.
func decodeEitherCodec(payload []byte, budget int) (blobPayloadEntry, error) {
	if len(payload) > 0 && payload[0] == payloadCodecColumnar {
		raw, err := decompressColumnarBlobPayload(payload[1:], budget)
		if err != nil {
			return blobPayloadEntry{}, err
		}
		return decodeColumnarBlobPayload(raw, budget)
	}
	return decodeProtoBlobPayload(payload, budget)
}

// compressedColumnarBlob encodes sv as the pump broadcasts it.
func compressedColumnarBlob(sv protocol.StreamValues, cycleStartSeqNr, observedTimestampNanos uint64) ([]byte, error) {
	b, err := encodeColumnarBlobPayload(sv, cycleStartSeqNr, observedTimestampNanos)
	if err != nil || len(b) == 0 {
		return b, err
	}
	return compressColumnarBlobPayload(b)
}

// columnarRaw decompresses a columnar blob for decodeColumnarBlobPayload.
func columnarRaw(t testing.TB, payload []byte) []byte {
	t.Helper()
	require.NotEmpty(t, payload)
	require.Equal(t, payloadCodecColumnar, payload[0])
	raw, err := decompressColumnarBlobPayload(payload[1:], maxColumnarBlobPayloadBytes)
	require.NoError(t, err)
	return raw
}

func Test_compressColumnarBlobPayload(t *testing.T) {
	raw, err := encodeColumnarBlobPayload(benchPriceValues(5000, 8, 1), 3, 4)
	require.NoError(t, err)
	blob, err := compressColumnarBlobPayload(raw)
	require.NoError(t, err)
	require.Equal(t, payloadCodecColumnar, blob[0])
	assert.Less(t, len(blob), len(raw))

	got, err := decompressColumnarBlobPayload(blob[1:], maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)
	require.Equal(t, raw, got)

	_, err = decompressColumnarBlobPayload(blob[1:], len(raw)-1)
	require.ErrorContains(t, err, "too large")
	// A blob never carries the payload uncompressed.
	_, err = decompressColumnarBlobPayload(raw, maxDecompressedBlobPayloadBytes)
	require.Error(t, err)
	_, err = compressColumnarBlobPayload(nil)
	require.Error(t, err)
}

// requireSameStreamValues compares decimals by coefficient and exponent, not
// by numeric value. The scale changes what the median picks and how a report
// encodes the value, so the columnar codec must keep it.
func requireSameStreamValues(t testing.TB, want, got protocol.StreamValues) {
	t.Helper()
	sameDecimal := func(id llotypes.StreamID, w, g decimal.Decimal) {
		assert.Equal(t, w.Exponent(), g.Exponent(), "stream %d exponent", id)
		assert.Equal(t, 0, w.Coefficient().Cmp(g.Coefficient()), "stream %d coefficient: want %s got %s", id, w.Coefficient(), g.Coefficient())
	}
	require.Len(t, got, len(want))
	for id, w := range want {
		g, ok := got[id]
		require.True(t, ok, "stream %d missing", id)
		require.IsType(t, w, g, "stream %d", id)
		switch w := w.(type) {
		case *protocol.Decimal:
			sameDecimal(id, w.Decimal(), g.(*protocol.Decimal).Decimal())
		case *protocol.Quote:
			gq := g.(*protocol.Quote)
			sameDecimal(id, w.Bid, gq.Bid)
			sameDecimal(id, w.Benchmark, gq.Benchmark)
			sameDecimal(id, w.Ask, gq.Ask)
		case *protocol.TimestampedStreamValue:
			gt := g.(*protocol.TimestampedStreamValue)
			assert.Equal(t, w.ObservedAtNanoseconds, gt.ObservedAtNanoseconds, "stream %d timestamp", id)
			sameDecimal(id, w.StreamValue.(*protocol.Decimal).Decimal(), gt.StreamValue.(*protocol.Decimal).Decimal())
		default:
			t.Fatalf("stream %d: unexpected type %T", id, w)
		}
	}
}

func Test_ColumnarBlobPayload_MatchesProto(t *testing.T) {
	sv := columnarSample(t)
	const cycle, observedAt = 77, 1_700_000_000_000_000_000

	protoPayload, err := marshalStreamValues(sv, cycle, observedAt)
	require.NoError(t, err)
	colPayload, err := compressedColumnarBlob(sv, cycle, observedAt)
	require.NoError(t, err)
	require.Equal(t, payloadCodecColumnar, colPayload[0])

	want, err := decodeEitherCodec(protoPayload, maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)
	got, err := decodeEitherCodec(colPayload, maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)

	assert.Equal(t, want.cycleStartSeqNr, got.cycleStartSeqNr)
	assert.Equal(t, want.observedTimestampNanos, got.observedTimestampNanos)
	assert.Equal(t, len(columnarRaw(t, colPayload)), got.size, "charged the decompressed size")
	delete(sv, 600)
	requireSameStreamValues(t, sv, want.values)
	requireSameStreamValues(t, sv, got.values)

	// The decoded values share backing arrays, but each must be its own
	// pointer, or aggregation could see one stream's value through another.
	seen := map[protocol.StreamValue]llotypes.StreamID{}
	for id, v := range got.values {
		if prev, ok := seen[v]; ok {
			t.Fatalf("streams %d and %d share a value", prev, id)
		}
		seen[v] = id
	}
}

func Test_ColumnarBlobPayload_Empty(t *testing.T) {
	for _, sv := range []protocol.StreamValues{nil, {}, {1: nil}} {
		b, err := encodeColumnarBlobPayload(sv, 1, 0)
		require.NoError(t, err)
		assert.Nil(t, b)
	}
}

func Test_ColumnarBlobPayload_EncodeErrors(t *testing.T) {
	tooBig := new(big.Int).Lsh(big.NewInt(1), protocol.MaxDecimalCoefficientBits)
	for name, sv := range map[string]protocol.StreamValues{
		"typed nil decimal":     {1: (*protocol.Decimal)(nil)},
		"typed nil quote":       {1: (*protocol.Quote)(nil)},
		"typed nil timestamped": {1: (*protocol.TimestampedStreamValue)(nil)},
		"timestamped quote":     {1: &protocol.TimestampedStreamValue{StreamValue: &protocol.Quote{}}},
		"timestamped nil":       {1: &protocol.TimestampedStreamValue{}},
		"unsupported type":      {1: unsupportedStreamValue{}},
		"exponent":              {1: protocol.ToDecimal(decimal.New(1, protocol.MaxDecimalExponent+1))},
		"coefficient":           {1: protocol.ToDecimal(decimal.NewFromBigInt(tooBig, 0))},
		"too many streams":      manyStreams(protocol.MaxObservationStreamValuesLength + 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := encodeColumnarBlobPayload(sv, 1, 0)
			require.Error(t, err)
		})
	}
}

func Test_ColumnarBlobPayload_DecimalBounds(t *testing.T) {
	widest := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), protocol.MaxDecimalCoefficientBits), big.NewInt(1))
	for name, d := range map[string]decimal.Decimal{
		"largest exponent":     decimal.New(1, protocol.MaxDecimalExponent),
		"smallest exponent":    decimal.New(-1, -protocol.MaxDecimalExponent),
		"exponent above":       decimal.New(1, protocol.MaxDecimalExponent+1),
		"exponent below":       decimal.New(1, -protocol.MaxDecimalExponent-1),
		"widest coefficient":   decimal.NewFromBigInt(widest, 0),
		"widest negative":      decimal.NewFromBigInt(new(big.Int).Neg(widest), 0),
		"coefficient too wide": decimal.NewFromBigInt(new(big.Int).Lsh(big.NewInt(1), protocol.MaxDecimalCoefficientBits), 0),
		"min int64":            decimal.New(math.MinInt64, -8),
	} {
		t.Run(name, func(t *testing.T) {
			want := protocol.CheckObservedDecimal(d)
			b, err := encodeColumnarBlobPayload(protocol.StreamValues{1: protocol.ToDecimal(d)}, 1, 0)
			if want != nil {
				require.EqualError(t, err, want.Error())
				return
			}
			require.NoError(t, err)
			got, err := decodeColumnarBlobPayload(b, maxDecompressedBlobPayloadBytes)
			require.NoError(t, err)
			require.Equal(t, d.String(), got.values[1].(*protocol.Decimal).Decimal().String())
		})
	}
}

// unsupportedStreamValue is a stream value type neither blob codec knows.
type unsupportedStreamValue struct{ protocol.StreamValue }

// manyStreams has n streams of the same small decimal.
func manyStreams(n int) protocol.StreamValues {
	sv := make(protocol.StreamValues, n)
	for i := range n {
		sv[llotypes.StreamID(i+1)] = protocol.ToDecimal(decimal.New(1, 0)) //nolint:gosec // G115 bounded
	}
	return sv
}

// marshalColumnar marshals a hand built payload, for the error cases the
// encoder will not produce.
func marshalColumnar(t testing.TB, pb *protocol.LLOColumnarBlobPayloadProto) []byte {
	t.Helper()
	raw, err := proto.Marshal(pb)
	require.NoError(t, err)
	return raw
}

func Test_decodeColumnarBlobPayload_Errors(t *testing.T) {
	// Streams 1 and 3: 1.23 and a coefficient one past int64, escaped.
	valid := func() *protocol.LLOColumnarBlobPayloadProto {
		return &protocol.LLOColumnarBlobPayloadProto{
			CycleStartSeqNr:   1,
			StreamIDGaps:      []uint32{1, 2},
			Kinds:             []byte{columnarKindDecimal, columnarKindDecimal},
			Exponents:         []int32{-2, 0},
			Coefficients:      []int64{123, 0},
			EscapedIndexGaps:  []uint32{1},
			EscapedLengths:    []int32{8},
			EscapedMagnitudes: []byte{0x80, 0, 0, 0, 0, 0, 0, 0},
		}
	}
	got, err := decodeColumnarBlobPayload(marshalColumnar(t, valid()), maxDecompressedBlobPayloadBytes)
	require.NoError(t, err, "the base case decodes")
	require.Equal(t, "1.23", got.values[1].(*protocol.Decimal).Decimal().String())
	require.Equal(t, "9223372036854775808", got.values[3].(*protocol.Decimal).Decimal().String())

	type pb = protocol.LLOColumnarBlobPayloadProto
	for name, tc := range map[string]struct {
		mutate func(*pb)
		errMsg string
	}{
		"zero cycle":           {func(p *pb) { p.CycleStartSeqNr = 0 }, "no cycle start seqNr"},
		"too many streams":     {func(p *pb) { p.StreamIDGaps = slices.Repeat([]uint32{1}, protocol.MaxObservationStreamValuesLength+1) }, "too many stream values"},
		"kinds short":          {func(p *pb) { p.Kinds = p.Kinds[:1] }, "1 kinds for 2 streams"},
		"repeated id":          {func(p *pb) { p.StreamIDGaps[1] = 0 }, "not strictly ascending"},
		"id sum overflows":     {func(p *pb) { p.StreamIDGaps = []uint32{math.MaxUint32, 1} }, "stream ID out of range"},
		"unknown kind":         {func(p *pb) { p.Kinds[0] = 3 }, "unknown value kind 3"},
		"quote short":          {func(p *pb) { p.Kinds[0] = columnarKindQuote }, "exponents and 2 coefficients for 4 decimals"},
		"exponents short":      {func(p *pb) { p.Exponents = p.Exponents[:1] }, "1 exponents and 2 coefficients"},
		"coefficients long":    {func(p *pb) { p.Coefficients = append(p.Coefficients, 1) }, "2 exponents and 3 coefficients"},
		"timestamp missing":    {func(p *pb) { p.Kinds[0] = columnarKindTimestampedDecimal }, "0 timestamps for 1 timestamped streams"},
		"timestamp extra":      {func(p *pb) { p.TimestampDeltas = []int64{1} }, "1 timestamps for 0 timestamped streams"},
		"exponent":             {func(p *pb) { p.Exponents[0] = protocol.MaxDecimalExponent + 1 }, "decimal exponent out of range"},
		"negative exponent":    {func(p *pb) { p.Exponents[0] = -protocol.MaxDecimalExponent - 1 }, "decimal exponent out of range"},
		"escaped exponent":     {func(p *pb) { p.Exponents[1] = protocol.MaxDecimalExponent + 1 }, "decimal exponent out of range"},
		"escape counts":        {func(p *pb) { p.EscapedLengths = nil }, "differ in count"},
		"escape past decimals": {func(p *pb) { p.EscapedIndexGaps[0] = 2 }, "escaped index out of range"},
		"escape over value":    {func(p *pb) { p.EscapedIndexGaps[0] = 0 }, "escaped index out of range"},
		"escape repeated": {func(p *pb) {
			p.EscapedIndexGaps = append(p.EscapedIndexGaps, 0)
			p.EscapedLengths = append(p.EscapedLengths, 1)
			p.EscapedMagnitudes = append(p.EscapedMagnitudes, 1)
		}, "escaped indexes not strictly ascending"},
		"escape length zero":   {func(p *pb) { p.EscapedLengths[0] = 0 }, "decimal coefficient out of range"},
		"escape too long":      {func(p *pb) { p.EscapedLengths[0] = maxColumnarMagnitudeBytes + 1 }, "decimal coefficient out of range"},
		"escape past bytes":    {func(p *pb) { p.EscapedLengths[0] = 9 }, "decimal coefficient out of range"},
		"escape trailing":      {func(p *pb) { p.EscapedMagnitudes = append(p.EscapedMagnitudes, 1) }, "1 trailing escaped bytes"},
		"escape min int32":     {func(p *pb) { p.EscapedLengths[0] = math.MinInt32 }, "decimal coefficient out of range"},
		"coefficient too wide": {func(p *pb) { p.EscapedLengths[0] = 25; p.EscapedMagnitudes = make([]byte, 25) }, "decimal coefficient out of range"},
	} {
		t.Run(name, func(t *testing.T) {
			p := valid()
			tc.mutate(p)
			_, err := decodeColumnarBlobPayload(marshalColumnar(t, p), maxDecompressedBlobPayloadBytes)
			require.ErrorContains(t, err, tc.errMsg)
		})
	}

	t.Run("column split in runs", func(t *testing.T) {
		// One stream ID per occurrence of the packed field. protobuf-go
		// would copy the whole column again for each one.
		var raw []byte
		raw = protowire.AppendTag(raw, 1, protowire.VarintType)
		raw = protowire.AppendVarint(raw, 1)
		for range 20_000 {
			raw = protowire.AppendTag(raw, 3, protowire.BytesType)
			raw = protowire.AppendBytes(raw, []byte{1})
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := decodeColumnarBlobPayload(raw, maxColumnarBlobPayloadBytes)
		runtime.ReadMemStats(&after)
		require.ErrorContains(t, err, "field 3 occurs more than once")
		assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<10))
	})
	t.Run("unknown field", func(t *testing.T) {
		raw := marshalColumnar(t, valid())
		raw = protowire.AppendTag(raw, 20, protowire.BytesType)
		raw = protowire.AppendBytes(raw, []byte("later"))
		raw = protowire.AppendTag(raw, 20, protowire.VarintType)
		raw = protowire.AppendVarint(raw, 7)
		_, err := decodeColumnarBlobPayload(raw, maxDecompressedBlobPayloadBytes)
		require.NoError(t, err)
	})
	t.Run("not a proto", func(t *testing.T) {
		_, err := decodeColumnarBlobPayload([]byte{0xff, 0xff}, maxDecompressedBlobPayloadBytes)
		require.ErrorContains(t, err, "unmarshal columnar blob payload")
	})
	t.Run("over budget", func(t *testing.T) {
		raw := marshalColumnar(t, valid())
		_, err := decodeColumnarBlobPayload(raw, len(raw)-1)
		require.ErrorContains(t, err, "too large")
	})
}

// The widest payload the encoder can write fits maxColumnarBlobPayloadBytes,
// which stays well below the generic blob decompression limit.
func TestColumnarBlobPayload_WorstCaseFits(t *testing.T) {
	widest := new(big.Int).Neg(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), protocol.MaxDecimalCoefficientBits), big.NewInt(1)))
	d := decimal.NewFromBigInt(widest, -protocol.MaxDecimalExponent)
	n := protocol.MaxObservationStreamValuesLength
	sv := make(protocol.StreamValues, n)
	gap := math.MaxUint32 / n
	for i := range n {
		sv[llotypes.StreamID((i+1)*gap)] = &protocol.Quote{Bid: d, Benchmark: d, Ask: d} //nolint:gosec // G115 bounded
	}
	raw, err := encodeColumnarBlobPayload(sv, math.MaxUint64, math.MaxUint64)
	require.NoError(t, err)
	require.LessOrEqual(t, len(raw), maxColumnarBlobPayloadBytes)
	require.Less(t, maxColumnarBlobPayloadBytes, maxDecompressedBlobPayloadBytes/8)

	blob, err := compressColumnarBlobPayload(raw)
	require.NoError(t, err)
	got, err := decodeEitherCodec(blob, maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)
	requireSameStreamValues(t, sv, got.values)
}

// A columnar blob that declares more than maxColumnarBlobPayloadBytes is
// refused before the decoder allocates its destination, whatever the
// observation's remaining budget.
func Test_decompressColumnarBlobPayload_Limit(t *testing.T) {
	bomb, err := withTestBlobEncoder(func(e *blobEncoder) ([]byte, error) {
		enc, err := e.encoder()
		if err != nil {
			return nil, err
		}
		return enc.EncodeAll(make([]byte, maxColumnarBlobPayloadBytes+1), nil), nil
	})
	require.NoError(t, err)
	require.Less(t, len(bomb), 1024, "a run of zeros compresses to almost nothing")

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = decompressColumnarBlobPayload(bomb, maxDecompressedBlobPayloadBytes)
	runtime.ReadMemStats(&after)
	require.ErrorContains(t, err, "declared decompressed columnar blob payload too large")
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<10), "allocated before refusing")
}

// The columnar codec is only for blobs, so the precursor and KV records must
// refuse it.
func Test_decodeFramedPayload_RejectsColumnar(t *testing.T) {
	payload, err := compressedColumnarBlob(columnarSample(t), 1, 0)
	require.NoError(t, err)
	_, err = decodeFramedPayload(payload, maxDecompressedBlobPayloadBytes, "precursor")
	require.ErrorContains(t, err, "unknown precursor codec 2")
}

// Whatever bytes a peer sends, the decoder must not panic and must allocate in
// proportion to the input. What it accepts must survive a round trip through
// both blob codecs.
func Fuzz_decodeColumnarBlobPayload(f *testing.F) {
	for _, sv := range []protocol.StreamValues{
		columnarSample(f),
		{1: protocol.ToDecimal(decimal.New(1, 0))},
	} {
		raw, err := encodeColumnarBlobPayload(sv, 3, 4)
		require.NoError(f, err)
		f.Add(raw)
	}
	f.Add([]byte{})
	// protobuf-go builds a message type's codec on its first unmarshal, which
	// would be charged to the first input.
	_, _ = decodeColumnarBlobPayload(nil, maxColumnarBlobPayloadBytes)
	f.Fuzz(func(t *testing.T, raw []byte) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		entry, err := decodeColumnarBlobPayload(raw, maxColumnarBlobPayloadBytes)
		runtime.ReadMemStats(&after)
		// A decimal costs at least two input bytes and decodes to a value,
		// a map entry and a big integer.
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 128*uint64(len(raw))+16<<10 {
			t.Fatalf("decoding %d bytes allocated %d", len(raw), allocated)
		}
		if err != nil {
			return
		}
		re, err := encodeColumnarBlobPayload(entry.values, entry.cycleStartSeqNr, entry.observedTimestampNanos)
		require.NoError(t, err)
		if len(entry.values) == 0 {
			require.Nil(t, re)
			return
		}
		again, err := decodeColumnarBlobPayload(re, maxColumnarBlobPayloadBytes)
		require.NoError(t, err)
		require.Equal(t, exactValues(entry.values), exactValues(again.values))
		viaProto, err := marshalStreamValues(entry.values, entry.cycleStartSeqNr, entry.observedTimestampNanos)
		require.NoError(t, err)
		back, err := decodeProtoBlobPayload(viaProto, maxDecompressedBlobPayloadBytes)
		require.NoError(t, err)
		requireSameStreamValues(t, entry.values, back.values)
	})
}

// benchPriceValues draws n prices spread over 1e-2 to 1e6 with the given
// number of decimal places, each oracle's a few parts per million off.
// Eighteen places puts most coefficients past int64, which the columnar codec
// escapes.
func benchPriceValues(n int, places int32, oracle int64) protocol.StreamValues {
	r := rand.New(rand.NewSource(42)) //nolint:gosec // deterministic test data
	sv := make(protocol.StreamValues, n)
	scale := new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(places)), nil))
	for i := range n {
		price := math.Pow(10, r.Float64()*8-2) * (1 + float64(oracle)*1e-6)
		c, _ := new(big.Float).Mul(big.NewFloat(price), scale).Int(nil)
		sv[llotypes.StreamID(i+1)] = protocol.ToDecimal(decimal.NewFromBigInt(c, -places)) //nolint:gosec // G115 bounded
	}
	return sv
}

func Benchmark_BlobPayloadCodecs(b *testing.B) {
	for _, places := range []int32{8, 18} {
		sv := benchPriceValues(5000, places, 1)
		for _, codec := range benchBlobCodecs {
			payload, err := codec.encode(sv, 1, 1)
			require.NoError(b, err)
			name := fmt.Sprintf("%s/places=%d", codec.name, places)
			b.Run(name+"/encode", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := codec.encode(sv, 1, 1); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(len(payload))/float64(len(sv)), "bytes/value")
			})
			b.Run(name+"/decode", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := decodeEitherCodec(payload, maxDecompressedBlobPayloadBytes); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// The pump broadcasts columnar blobs, and the observation path reads them
// back.
func Test_blobPump_WritesColumnar(t *testing.T) {
	bc := newFakeBroadcaster()
	p := newBlobPump(logger.Test(t), blobPumpParams{
		bbf:                bc,
		ds:                 mockDS(),
		configDigest:       ocrtypes.ConfigDigest{1},
		observationTimeout: tests.WaitTimeout(t),
		broadcastTimeout:   tests.WaitTimeout(t),
	})
	p.Start()
	t.Cleanup(func() { assert.True(t, p.Close(), "pump did not stop cleanly") })

	p.SetInput(pumpInputFor(2))
	p.Take(2)
	require.Eventually(t, func() bool { return p.Cycles() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
	p.SetInput(pumpInputFor(3))
	snap, reason := p.Take(3)
	require.NotNil(t, snap, "reason: %s", reason)

	var handle ocr3_1types.BlobHandle
	require.NoError(t, handle.UnmarshalBinary(snap.blobHandleBytes))
	payload, err := bc.FetchBlob(tests.Context(t), handle)
	require.NoError(t, err)
	require.Equal(t, payloadCodecColumnar, payload[0])

	obs, err := encodeObservation(Observation{}, [][]byte{snap.blobHandleBytes})
	require.NoError(t, err)
	decoded, err := fetchBlobsAndDecodeObservation(tests.Context(t), obs, bc, nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, decoded.CycleStartSeqNr)
	requireSameStreamValues(t, protocol.StreamValues{100: protocol.ToDecimal(decimal.NewFromInt(7))}, decoded.StreamValues)
}
