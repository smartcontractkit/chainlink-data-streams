package llo

import (
	"bytes"
	"math"
	"math/big"
	"slices"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

func protoBlob(t *testing.T, raw []byte) []byte {
	t.Helper()
	payload, err := encodeBlobPayload(raw)
	require.NoError(t, err)
	return payload
}

func streamValueProto(t *testing.T, v protocol.StreamValue) []byte {
	t.Helper()
	pb, err := streamValuesToProto(protocol.StreamValues{1: v})
	require.NoError(t, err)
	b, err := proto.Marshal(pb[1])
	require.NoError(t, err)
	return b
}

func blobEntry(value []byte, extra ...byte) []byte {
	e := protowire.AppendTag(nil, mapEntryKeyField, protowire.VarintType)
	e = protowire.AppendVarint(e, 1)
	e = protowire.AppendTag(e, mapEntryValueField, protowire.BytesType)
	e = protowire.AppendBytes(e, value)
	return append(e, extra...)
}

func blobWithEntry(entry []byte) []byte {
	raw := protowire.AppendTag(nil, blobCycleStartField, protowire.VarintType)
	raw = protowire.AppendVarint(raw, 1)
	raw = protowire.AppendTag(raw, blobStreamValuesField, protowire.BytesType)
	return protowire.AppendBytes(raw, entry)
}

func unknownField() []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, 9, protowire.VarintType), 0)
}

func TestProtoBlob_RefusesExtraFields(t *testing.T) {
	honest, err := marshalStreamValues(columnarSample(t), 1, 2)
	require.NoError(t, err)
	_, err = decodeProtoBlobPayload(honest, maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)
	raw, err := decodeBlobPayload(honest, maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)

	value := streamValueProto(t, protocol.ToDecimal(decimal.New(5, -2)))
	_, err = decodeProtoBlobPayload(protoBlob(t, blobWithEntry(blobEntry(value))), maxDecompressedBlobPayloadBytes)
	require.NoError(t, err, "the hand-built blob is valid as it stands")

	for name, tc := range map[string]struct {
		raw    []byte
		errMsg string
	}{
		"top-level unknown field": {append(raw, unknownField()...), "unexpected field 9"},
		"cycle start twice": {
			protowire.AppendVarint(protowire.AppendTag(raw, blobCycleStartField, protowire.VarintType), 3), "unexpected field 1"},
		"entry unknown field":        {blobWithEntry(blobEntry(value, unknownField()...)), "unexpected field 9"},
		"stream value unknown field": {blobWithEntry(blobEntry(append(value, unknownField()...))), "unexpected field 9"},
		"entry key twice": {
			blobWithEntry(blobEntry(value, protowire.AppendVarint(protowire.AppendTag(nil, mapEntryKeyField, protowire.VarintType), 2)...)), "unexpected field 1"},
		"stream value type twice": {
			blobWithEntry(blobEntry(append(slices.Clip(value), bytes.Repeat(protowire.AppendVarint(protowire.AppendTag(nil, streamValueTypeField, protowire.VarintType), 0), 2)...))), "unexpected field 1"},
		"entry longer than any value": {
			blobWithEntry(blobEntry(append(value, protowire.AppendBytes(protowire.AppendTag(nil, streamValueBytesField, protowire.BytesType), make([]byte, maxProtoBlobEntryBytes))...))),
			"longer than any value"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeProtoBlobPayload(protoBlob(t, tc.raw), maxDecompressedBlobPayloadBytes)
			require.ErrorContains(t, err, tc.errMsg)
		})
	}
}

// The entry bound must admit the widest values decode accepts.
func TestProtoBlob_EntryBoundFits(t *testing.T) {
	c := new(big.Int).Lsh(big.NewInt(1), protocol.MaxDecimalCoefficientBits)
	d := decimal.NewFromBigInt(c.Sub(c, big.NewInt(1)), -protocol.MaxDecimalExponent)
	for _, v := range []protocol.StreamValue{
		&protocol.Quote{Bid: d.Neg(), Benchmark: d.Neg(), Ask: d.Neg()},
		&protocol.TimestampedStreamValue{ObservedAtNanoseconds: math.MaxUint64, StreamValue: protocol.ToDecimal(d.Neg())},
	} {
		payload, err := marshalStreamValues(protocol.StreamValues{math.MaxUint32: v}, math.MaxUint64, math.MaxUint64)
		require.NoError(t, err)
		_, err = decodeProtoBlobPayload(payload, maxDecompressedBlobPayloadBytes)
		require.NoError(t, err)
	}
}

// The count stops at the cap, before the rest of the blob is read: here at the
// unknown field after the entries.
func TestProtoBlob_StopsCountingAtTheCap(t *testing.T) {
	raw := protowire.AppendVarint(protowire.AppendTag(nil, blobCycleStartField, protowire.VarintType), 1)
	for range protocol.MaxObservationStreamValuesLength + 1 {
		raw = protowire.AppendBytes(protowire.AppendTag(raw, blobStreamValuesField, protowire.BytesType), nil)
	}
	_, err := decodeProtoBlobPayload(protoBlob(t, append(raw, unknownField()...)), maxDecompressedBlobPayloadBytes)
	require.ErrorContains(t, err, "too many stream values")
}
