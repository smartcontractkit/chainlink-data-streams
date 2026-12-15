package llo

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"slices"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// payloadCodecColumnar frames a blob payload as an LLOColumnarBlobPayloadProto
// compressed with zstd: the codec byte, then one zstd frame of the marshaled
// proto (blobEncoder.compressColumnar). The blob pump writes every blob this
// way. Blobs in the older LLOBlobPayloadProto framing still decode.
//
// Only blobs may use it. Each node decodes blobs on its own and never digests
// them, so their bytes need not match across oracles. The precursor and KV
// records are consensus bytes, and decodeFramedPayload rejects this codec for
// them.
const payloadCodecColumnar byte = 2

// Value kinds, one byte per stream in LLOColumnarBlobPayloadProto.Kinds.
const (
	columnarKindDecimal            byte = 0
	columnarKindQuote              byte = 1 // bid, benchmark, ask
	columnarKindTimestampedDecimal byte = 2
)

// maxColumnarMagnitudeBytes limits an escaped magnitude's length before the
// decoder reads it. protocol.CheckObservedDecimalParts applies the coefficient
// limit itself, as the proto codec's decode does.
const maxColumnarMagnitudeBytes = (protocol.MaxDecimalCoefficientBits + 7) / 8

// maxColumnarBlobPayloadBytes is the largest marshaled columnar payload an
// honest writer produces, and the decompression limit for a columnar blob.
//
// The decoder allocates the size a zstd frame declares before decompressing
// it, so this limit is what a peer can make every oracle allocate for one
// blob. Deriving it from the format keeps it about a tenth of
// maxDecompressedBlobPayloadBytes. The widest stream is a quote of three
// escaped coefficients: an ID gap, a kind and per decimal an exponent, a
// coefficient, an escape index, an escape length and the magnitude. On top
// come the two header fields and a tag and length for each of the eight
// column fields. TestColumnarBlobPayload_WorstCaseFits checks the encoder
// against it.
const (
	maxColumnarBytesPerStream   = binary.MaxVarintLen32 + 1 + 3*(binary.MaxVarintLen32+binary.MaxVarintLen64+2*binary.MaxVarintLen32+maxColumnarMagnitudeBytes)
	maxColumnarBlobPayloadBytes = protocol.MaxObservationStreamValuesLength*maxColumnarBytesPerStream + 2*(1+binary.MaxVarintLen64) + 8*(1+binary.MaxVarintLen32)
)

// encodeColumnarBlobPayload marshals stream values as an
// LLOColumnarBlobPayloadProto, for blobEncoder.compressColumnar to frame.
// Returns nil when no stream has a value.
//
// Exponents are written as they are, never normalized, so a value decodes to
// the original scale. A signed zero from a hand built protobuf becomes zero.
func encodeColumnarBlobPayload(sv protocol.StreamValues, cycleStartSeqNr, observedTimestampNanos uint64) ([]byte, error) {
	ids := make([]llotypes.StreamID, 0, len(sv))
	for id, v := range sv {
		if v != nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > protocol.MaxObservationStreamValuesLength {
		return nil, fmt.Errorf("too many stream values: %d (max %d)", len(ids), protocol.MaxObservationStreamValuesLength)
	}
	slices.Sort(ids)

	pb := &protocol.LLOColumnarBlobPayloadProto{
		CycleStartSeqNr:              cycleStartSeqNr,
		ObservedTimestampNanoseconds: observedTimestampNanos,
		StreamIDGaps:                 make([]uint32, len(ids)),
		Kinds:                        make([]byte, len(ids)),
		Exponents:                    make([]int32, 0, len(ids)),
		Coefficients:                 make([]int64, 0, len(ids)),
	}
	lastEscaped := 0
	addDecimal := func(d decimal.Decimal) error {
		c := d.Coefficient()
		if err := protocol.CheckObservedDecimalParts(int64(d.Exponent()), c.BitLen()); err != nil {
			return err
		}
		pb.Exponents = append(pb.Exponents, d.Exponent())
		if c.IsInt64() {
			pb.Coefficients = append(pb.Coefficients, c.Int64())
			return nil
		}
		i := len(pb.Coefficients)
		pb.Coefficients = append(pb.Coefficients, 0)
		pb.EscapedIndexGaps = append(pb.EscapedIndexGaps, uint32(i-lastEscaped)) //nolint:gosec // G115 bounded by 3*MaxObservationStreamValuesLength
		lastEscaped = i
		size := (c.BitLen() + 7) / 8
		l := int32(size) //nolint:gosec // G115 bounded by CheckObservedDecimalParts
		if c.Sign() < 0 {
			l = -l
		}
		pb.EscapedLengths = append(pb.EscapedLengths, l)
		start := len(pb.EscapedMagnitudes)
		pb.EscapedMagnitudes = append(pb.EscapedMagnitudes, make([]byte, size)...)
		c.FillBytes(pb.EscapedMagnitudes[start:])
		return nil
	}
	prev := llotypes.StreamID(0)
	for i, id := range ids {
		pb.StreamIDGaps[i] = id - prev
		prev = id
		var err error
		switch v := sv[id].(type) {
		case *protocol.Decimal:
			if v == nil {
				return nil, fmt.Errorf("stream %d: %w", id, protocol.ErrNilStreamValue)
			}
			pb.Kinds[i] = columnarKindDecimal
			err = addDecimal(v.Decimal())
		case *protocol.Quote:
			if v == nil {
				return nil, fmt.Errorf("stream %d: %w", id, protocol.ErrNilStreamValue)
			}
			pb.Kinds[i] = columnarKindQuote
			for _, d := range []decimal.Decimal{v.Bid, v.Benchmark, v.Ask} {
				if err = addDecimal(d); err != nil {
					break
				}
			}
		case *protocol.TimestampedStreamValue:
			if v == nil {
				return nil, fmt.Errorf("stream %d: %w", id, protocol.ErrNilStreamValue)
			}
			inner, ok := v.StreamValue.(*protocol.Decimal)
			if !ok || inner == nil {
				return nil, fmt.Errorf("stream %d: a timestamped value must wrap a decimal, got %T", id, v.StreamValue)
			}
			pb.Kinds[i] = columnarKindTimestampedDecimal
			err = addDecimal(inner.Decimal())
			// The reader adds the wrapped difference back modulo 2^64, which
			// restores every timestamp exactly. A timestamp close to
			// observedAt costs a byte or two.
			pb.TimestampDeltas = append(pb.TimestampDeltas, int64(v.ObservedAtNanoseconds-observedTimestampNanos)) //nolint:gosec // G115 wraps on purpose
		default:
			return nil, fmt.Errorf("stream %d: unsupported stream value type %T", id, v)
		}
		if err != nil {
			return nil, err
		}
	}

	raw, err := proto.Marshal(pb)
	if err != nil {
		return nil, fmt.Errorf("marshal columnar blob payload: %w", err)
	}
	if len(raw) > maxColumnarBlobPayloadBytes {
		return nil, fmt.Errorf("columnar blob payload too large: %d > %d bytes", len(raw), maxColumnarBlobPayloadBytes)
	}
	return raw, nil
}

// decodeColumnarBlobPayload decodes a marshaled LLOColumnarBlobPayloadProto
// from an untrusted peer. It applies the bounds the proto blob path applies
// and checks that the columns agree with each other.
func decodeColumnarBlobPayload(raw []byte, budget int) (blobPayloadEntry, error) {
	if len(raw) > budget {
		return blobPayloadEntry{}, fmt.Errorf("decompressed blob payload too large: %d > %d bytes", len(raw), budget)
	}
	if err := checkColumnarFieldsOnce(raw); err != nil {
		return blobPayloadEntry{}, err
	}
	pb := &protocol.LLOColumnarBlobPayloadProto{}
	if err := proto.Unmarshal(raw, pb); err != nil {
		return blobPayloadEntry{}, fmt.Errorf("unmarshal columnar blob payload: %w", err)
	}
	if pb.CycleStartSeqNr == 0 {
		return blobPayloadEntry{}, errors.New("blob payload carries no cycle start seqNr")
	}
	n := len(pb.StreamIDGaps)
	if n > protocol.MaxObservationStreamValuesLength {
		return blobPayloadEntry{}, fmt.Errorf("blob payload has too many stream values: %d (max %d)", n, protocol.MaxObservationStreamValuesLength)
	}
	if len(pb.Kinds) != n {
		return blobPayloadEntry{}, fmt.Errorf("columnar blob payload: %d kinds for %d streams", len(pb.Kinds), n)
	}

	ids := make([]llotypes.StreamID, n)
	id := uint64(0)
	for i, gap := range pb.StreamIDGaps {
		if i > 0 && gap == 0 {
			return blobPayloadEntry{}, errors.New("columnar blob payload: stream IDs not strictly ascending")
		}
		id += uint64(gap)
		if id > math.MaxUint32 {
			return blobPayloadEntry{}, errors.New("columnar blob payload: stream ID out of range")
		}
		ids[i] = llotypes.StreamID(id)
	}
	nDecimals, nQuotes, nTimestamps := 0, 0, 0
	for _, k := range pb.Kinds {
		switch k {
		case columnarKindDecimal:
			nDecimals++
		case columnarKindQuote:
			nDecimals += 3
			nQuotes++
		case columnarKindTimestampedDecimal:
			nDecimals++
			nTimestamps++
		default:
			return blobPayloadEntry{}, fmt.Errorf("columnar blob payload: unknown value kind %d", k)
		}
	}
	exps, coefs := pb.Exponents, pb.Coefficients
	if len(exps) != nDecimals || len(coefs) != nDecimals {
		return blobPayloadEntry{}, fmt.Errorf("columnar blob payload: %d exponents and %d coefficients for %d decimals", len(exps), len(coefs), nDecimals)
	}
	if len(pb.TimestampDeltas) != nTimestamps {
		return blobPayloadEntry{}, fmt.Errorf("columnar blob payload: %d timestamps for %d timestamped streams", len(pb.TimestampDeltas), nTimestamps)
	}
	if len(pb.EscapedLengths) != len(pb.EscapedIndexGaps) {
		return blobPayloadEntry{}, errors.New("columnar blob payload: escaped indexes and lengths differ in count")
	}

	decs := make([]decimal.Decimal, nDecimals)
	var escaped []bool
	if len(pb.EscapedIndexGaps) > 0 {
		escaped = make([]bool, nDecimals)
	}
	// NewFromBigInt copies the coefficient, so all escapes can share this scratch space.
	var coefficient big.Int
	idx, mags := 0, pb.EscapedMagnitudes
	for i, gap := range pb.EscapedIndexGaps {
		if i > 0 && gap == 0 {
			return blobPayloadEntry{}, errors.New("columnar blob payload: escaped indexes not strictly ascending")
		}
		if uint64(gap) >= uint64(nDecimals-idx) {
			return blobPayloadEntry{}, errors.New("columnar blob payload: escaped index out of range")
		}
		idx += int(gap)
		// An escaped coefficient leaves a zero in the coefficients column.
		if coefs[idx] != 0 {
			return blobPayloadEntry{}, errors.New("columnar blob payload: escaped index out of range")
		}
		l := pb.EscapedLengths[i]
		neg := l < 0
		if neg {
			l = -l
		}
		if l <= 0 || l > maxColumnarMagnitudeBytes || int(l) > len(mags) {
			return blobPayloadEntry{}, fmt.Errorf("%w: escaped magnitude of %d bytes", protocol.ErrDecimalCoefficientOutOfRange, pb.EscapedLengths[i])
		}
		c := coefficient.SetBytes(mags[:l])
		mags = mags[l:]
		if neg {
			c.Neg(c)
		}
		if err := protocol.CheckObservedDecimalParts(int64(exps[idx]), c.BitLen()); err != nil {
			return blobPayloadEntry{}, err
		}
		decs[idx] = decimal.NewFromBigInt(c, exps[idx])
		escaped[idx] = true
	}
	if len(mags) != 0 {
		return blobPayloadEntry{}, fmt.Errorf("columnar blob payload: %d trailing escaped bytes", len(mags))
	}

	for i, c := range coefs {
		if escaped != nil && escaped[i] {
			continue
		}
		mag := uint64(c) //nolint:gosec // G115 two's complement, negated below
		if c < 0 {
			mag = -mag
		}
		if err := protocol.CheckObservedDecimalParts(int64(exps[i]), bits.Len64(mag)); err != nil {
			return blobPayloadEntry{}, err
		}
		decs[i] = decimal.New(c, exps[i])
	}

	// One backing array per type instead of an allocation per value.
	plain := make([]protocol.Decimal, 0, nDecimals-3*nQuotes)
	quotes := make([]protocol.Quote, 0, nQuotes)
	stamped := make([]protocol.TimestampedStreamValue, 0, nTimestamps)
	values := make(protocol.StreamValues, n)
	di, ti := 0, 0
	for i, id := range ids {
		switch pb.Kinds[i] {
		case columnarKindDecimal:
			plain = append(plain, protocol.Decimal(decs[di]))
			values[id] = &plain[len(plain)-1]
			di++
		case columnarKindQuote:
			quotes = append(quotes, protocol.Quote{Bid: decs[di], Benchmark: decs[di+1], Ask: decs[di+2]})
			values[id] = &quotes[len(quotes)-1]
			di += 3
		case columnarKindTimestampedDecimal:
			plain = append(plain, protocol.Decimal(decs[di]))
			stamped = append(stamped, protocol.TimestampedStreamValue{
				ObservedAtNanoseconds: pb.ObservedTimestampNanoseconds + uint64(pb.TimestampDeltas[ti]), //nolint:gosec // G115 wraps on purpose, see the encoder
				StreamValue:           &plain[len(plain)-1],
			})
			values[id] = &stamped[len(stamped)-1]
			di++
			ti++
		}
	}

	return blobPayloadEntry{
		values:                 values,
		size:                   len(raw),
		cycleStartSeqNr:        pb.CycleStartSeqNr,
		observedTimestampNanos: pb.ObservedTimestampNanoseconds,
	}, nil
}

// checkColumnarFieldsOnce rejects a payload in which a field of
// LLOColumnarBlobPayloadProto occurs more than once. For each occurrence of a
// packed field, protobuf-go allocates a new slice sized to the elements so far
// plus the new ones and copies the old ones over. A payload that splits a
// column into many one element runs would make unmarshaling quadratic in its
// size. The encoder writes each field once. Fields this build does not know
// are skipped, so a later writer can add some.
func checkColumnarFieldsOnce(raw []byte) error {
	const lastKnownField = 10
	var seen uint32
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return fmt.Errorf("unmarshal columnar blob payload: %w", protowire.ParseError(n))
		}
		if num <= lastKnownField {
			if seen&(1<<num) != 0 {
				return fmt.Errorf("columnar blob payload: field %d occurs more than once", num)
			}
			seen |= 1 << num
		}
		m := protowire.ConsumeFieldValue(num, typ, raw[n:])
		if m < 0 {
			return fmt.Errorf("unmarshal columnar blob payload: %w", protowire.ParseError(m))
		}
		raw = raw[n+m:]
	}
	return nil
}

// compressColumnar frames a payload from encodeColumnarBlobPayload as a blob
// carries it. The packed columns shrink each value, and zstd then removes
// what values share, such as repeated exponents.
func (e *blobEncoder) compressColumnar(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty columnar blob payload")
	}
	enc, err := e.encoder()
	if err != nil {
		return nil, err
	}
	out := enc.EncodeAll(raw, []byte{payloadCodecColumnar})
	if len(out) > MaxBlobPayloadBytes {
		return nil, fmt.Errorf("framed blob payload too large: %d bytes", len(out))
	}
	return out, nil
}

// decompressColumnarBlobPayload reverses blobEncoder.compressColumnar for a
// blob from an untrusted peer, starting after the codec byte. It returns what
// decodeColumnarBlobPayload reads, no larger than budget or
// maxColumnarBlobPayloadBytes.
func decompressColumnarBlobPayload(frame []byte, budget int) ([]byte, error) {
	budget = min(budget, maxColumnarBlobPayloadBytes)
	if budget <= 0 {
		return nil, errors.New("blob payload budget exhausted")
	}
	return decompressFrame(frame, budget, "columnar blob payload")
}
