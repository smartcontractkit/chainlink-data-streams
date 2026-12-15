package llo

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		layout, err := decompressColumnarBlobPayload(payload[1:], budget)
		if err != nil {
			return blobPayloadEntry{}, err
		}
		return decodeColumnarBlobPayload(layout, budget)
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

// columnarLayout decompresses a columnar blob for decodeColumnarBlobPayload.
func columnarLayout(t testing.TB, payload []byte) []byte {
	t.Helper()
	require.NotEmpty(t, payload)
	require.Equal(t, payloadCodecColumnar, payload[0])
	layout, err := decompressColumnarBlobPayload(payload[1:], maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)
	return layout
}

func Test_compressColumnarBlobPayload(t *testing.T) {
	layout, err := encodeColumnarBlobPayload(benchPriceValues(5000, 8, 1), 3, 4)
	require.NoError(t, err)
	blob, err := compressColumnarBlobPayload(layout)
	require.NoError(t, err)
	require.Equal(t, payloadCodecColumnar, blob[0])
	assert.Less(t, len(blob), len(layout))

	got, err := decompressColumnarBlobPayload(blob[1:], maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)
	require.Equal(t, layout[1:], got)

	_, err = decompressColumnarBlobPayload(blob[1:], len(layout)-2)
	require.ErrorContains(t, err, "too large")
	// A blob never carries the layout uncompressed.
	_, err = decompressColumnarBlobPayload(layout[1:], maxDecompressedBlobPayloadBytes)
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
	assert.Equal(t, len(columnarLayout(t, colPayload)), got.size, "charged the decompressed size")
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
			got, err := decodeColumnarBlobPayload(b[1:], maxDecompressedBlobPayloadBytes)
			require.NoError(t, err)
			require.Equal(t, d.String(), got.values[1].(*protocol.Decimal).Decimal().String())
		})
	}
}

// unsupportedStreamValue is a stream value type neither blob codec knows.
type unsupportedStreamValue struct{ protocol.StreamValue }

// columnarBody builds a payload body field by field, for the error cases the
// encoder will not produce.
type columnarBody []byte

func (b columnarBody) u(v uint64) columnarBody      { return binary.AppendUvarint(b, v) }
func (b columnarBody) s(v int64) columnarBody       { return binary.AppendVarint(b, v) }
func (b columnarBody) kinds(k ...byte) columnarBody { return appendKindRuns(b, k) }
func (b columnarBody) raw(v ...byte) columnarBody {
	return append(b, v...)
}

// columnarHeader writes version 1, cycle 1, observedAt 0 and n.
func columnarHeader(n uint64) columnarBody { return columnarBody(nil).u(1).u(1).u(0).u(n) }

func Test_decodeColumnarBlobPayload_Errors(t *testing.T) {
	expHdr := func(exp int64, escaped bool) uint64 {
		h := zigzag64(exp) << 1
		if escaped {
			h |= 1
		}
		return h
	}
	valid := columnarHeader(1).u(5).kinds(columnarKindDecimal).u(expHdr(-2, false)).s(123)
	got, err := decodeColumnarBlobPayload(valid, maxDecompressedBlobPayloadBytes)
	require.NoError(t, err, "the base case decodes")
	require.Equal(t, decimal.New(123, -2).String(), got.values[5].(*protocol.Decimal).Decimal().String())

	cases := map[string]struct {
		body   columnarBody
		budget int
		errMsg string
	}{
		"empty":            {columnarBody{}, 0, "truncated"},
		"version":          {columnarBody(nil).u(2).u(1).u(0).u(0), 0, "unsupported version 2"},
		"zero cycle":       {columnarBody(nil).u(1).u(0).u(0).u(0), 0, "no cycle start seqNr"},
		"too many streams": {columnarHeader(protocol.MaxObservationStreamValuesLength + 1), 0, "too many stream values"},
		"n past the bytes": {columnarHeader(3).u(1).raw(0), 0, "truncated"},
		"repeated id":      {columnarHeader(2).u(5).u(0).kinds(0, 0).u(0).u(0).s(1).s(1), 0, "not strictly ascending"},
		"id past uint32":   {columnarHeader(1).u(math.MaxUint32 + 1).kinds(0).u(0).s(1), 0, "stream ID out of range"},
		"id sum overflows": {columnarHeader(2).u(math.MaxUint32).u(1).kinds(0, 0).u(0).u(0).s(1).s(1), 0, "stream ID out of range"},
		"unknown kind":     {columnarHeader(1).u(5).kinds(3).u(0).s(1), 0, "unknown value kind 3"},
		"exponent":         {columnarHeader(1).u(5).kinds(0).u(expHdr(protocol.MaxDecimalExponent+1, false)).s(1), 0, "decimal exponent out of range"},
		"negative exponent": {
			columnarHeader(1).u(5).kinds(0).u(expHdr(-protocol.MaxDecimalExponent-1, false)).s(1), 0, "decimal exponent out of range",
		},
		"escaped length zero": {columnarHeader(1).u(5).kinds(0).u(expHdr(0, true)).s(0), 0, "decimal coefficient out of range"},
		"escaped too long": {
			columnarHeader(1).u(5).kinds(0).u(expHdr(0, true)).s(maxColumnarMagnitudeBytes + 1).raw(make([]byte, maxColumnarMagnitudeBytes+1)...), 0, "decimal coefficient out of range",
		},
		"escaped truncated": {columnarHeader(1).u(5).kinds(0).u(expHdr(0, true)).s(8).raw(1, 2, 3), 0, "truncated"},
		// The encoder escapes only coefficients outside an int64, without
		// leading zero bytes.
		"escaped int64":        {columnarHeader(1).u(5).kinds(0).u(expHdr(0, true)).s(1).raw(5), 0, "not in its shortest form"},
		"escaped min int64":    {columnarHeader(1).u(5).kinds(0).u(expHdr(0, true)).s(-8).raw(0x80, 0, 0, 0, 0, 0, 0, 0), 0, "not in its shortest form"},
		"escaped leading zero": {columnarHeader(1).u(5).kinds(0).u(expHdr(0, true)).s(9).raw(0, 0x80, 0, 0, 0, 0, 0, 0, 0), 0, "not in its shortest form"},
		"quote short":          {columnarHeader(1).u(5).kinds(1).u(0).u(0).s(1).s(1), 0, "truncated"},
		"timestamp missing":    {columnarHeader(1).u(5).kinds(2).u(0).s(1), 0, "truncated"},
		"no kind runs":         {columnarHeader(1).u(5).u(0).u(0).s(1), 0, "0 kind runs for 1 streams"},
		"too many kind runs":   {columnarHeader(1).u(5).u(2).raw(0).u(1).raw(0).u(1).u(0).s(1), 0, "2 kind runs for 1 streams"},
		"run past streams":     {columnarHeader(1).u(5).u(1).raw(0).u(2).u(0).s(1), 0, "do not cover the streams"},
		"runs short":           {columnarHeader(2).u(5).u(1).u(1).raw(0).u(1).u(0).u(0).s(1).s(1), 0, "do not cover the streams"},
		"trailing bytes":       {valid.raw(0), 0, "1 trailing bytes"},
		"over budget":          {valid, len(valid) - 1, "too large"},
		"overlong varint":      {columnarBody{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}, 0, "truncated"},
		"exponent truncated":   {columnarHeader(1).u(5).kinds(0).raw(0x80, 0x80), 0, "truncated"},
		// Padded varints and a run split in two decode to the same values as
		// the encoder's bytes, so they would give those values a second
		// encoding.
		"padded varint":   {columnarHeader(1).u(5).kinds(0).u(0).raw(0x80, 0x00), 0, "truncated"},
		"padded id":       {columnarHeader(1).raw(0x85, 0x80, 0x00).kinds(0).u(0).s(1), 0, "truncated"},
		"split kind runs": {columnarHeader(2).u(5).u(1).u(2).raw(0).u(1).raw(0).u(1).u(0).u(0).s(1).s(1), 0, "continues the one before it"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			budget := tc.budget
			if budget == 0 {
				budget = maxDecompressedBlobPayloadBytes
			}
			_, err := decodeColumnarBlobPayload(tc.body, budget)
			require.ErrorContains(t, err, tc.errMsg)
		})
	}
}

// The columnar codec is only for blobs, so the precursor and KV records must
// refuse it.
func Test_decodeFramedPayload_RejectsColumnar(t *testing.T) {
	payload, err := encodeColumnarBlobPayload(columnarSample(t), 1, 0)
	require.NoError(t, err)
	_, err = decodeFramedPayload(payload, maxDecompressedBlobPayloadBytes, "precursor")
	require.Error(t, err)
}

func Fuzz_decodeColumnarBlobPayload(f *testing.F) {
	for _, sv := range []protocol.StreamValues{
		columnarSample(f),
		{1: protocol.ToDecimal(decimal.New(1, 0))},
	} {
		payload, err := encodeColumnarBlobPayload(sv, 3, 4)
		require.NoError(f, err)
		f.Add(payload[1:])
	}
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, body []byte) {
		entry, err := decodeColumnarBlobPayload(body, maxDecompressedBlobPayloadBytes)
		if err != nil {
			return
		}
		// Whatever decodes is within the proto path's bounds. It must
		// re-encode in both codecs. The proto encoding must decode to the same
		// values.
		re, err := encodeColumnarBlobPayload(entry.values, entry.cycleStartSeqNr, entry.observedTimestampNanos)
		require.NoError(t, err)
		if len(entry.values) == 0 {
			require.Nil(t, re)
			return
		}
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

// A pump set to columnar broadcasts columnar blobs, and the observation path
// reads them back.
func Test_blobPump_WritesColumnar(t *testing.T) {
	bc := newFakeBroadcaster()
	p := newBlobPump(logger.Test(t), blobPumpParams{
		bbf:                bc,
		ds:                 mockDS(),
		configDigest:       ocrtypes.ConfigDigest{1},
		observationTimeout: tests.WaitTimeout(t),
		broadcastTimeout:   tests.WaitTimeout(t),
		columnar:           true,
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

func fetchBlobsAndDecodeObservation(ctx context.Context, raw ocrtypes.Observation, bf ocr3_1types.BlobFetcher, memo *roundBlobPayloads) (Observation, error) {
	return (&Plugin{allowColumnarBlobs: true}).fetchBlobsAndDecodeObservation(ctx, raw, bf, memo)
}

func TestColumnarAdmissionByConfig(t *testing.T) {
	b := newFakeBroadcaster()
	payload, err := compressedColumnarBlob(columnarSample(t), 1, 2)
	require.NoError(t, err)
	h, err := b.BroadcastBlob(t.Context(), payload, nil)
	require.NoError(t, err)
	hb, err := h.MarshalBinary()
	require.NoError(t, err)
	obs, err := encodeObservation(Observation{}, [][]byte{hb})
	require.NoError(t, err)
	for _, allow := range []bool{false, true} {
		raw, err := (protocol.OffchainConfig{AllowColumnarBlobs: allow}).Encode()
		require.NoError(t, err)
		cfg, err := protocol.DecodeOffchainConfig(raw)
		require.NoError(t, err)
		p := &Plugin{allowColumnarBlobs: cfg.AllowColumnarBlobs, BlobPayloads: newBlobPayloadCache()}
		_, err = p.fetchBlobsDecodeAndValidateObservation(t.Context(), 2, ao(0, obs), b)
		if allow {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "columnar blobs disabled")
		}
	}
}
