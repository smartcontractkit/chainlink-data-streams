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
	vals := make([]protocol.StreamValue, len(ids))
	for i, id := range ids {
		vals[i] = sv[id]
	}

	pb, err := buildColumns(ids, vals, observedTimestampNanos)
	if err != nil {
		return nil, err
	}
	pb.CycleStartSeqNr = cycleStartSeqNr
	pb.ObservedTimestampNanoseconds = observedTimestampNanos
	raw, err := proto.Marshal(pb)
	if err != nil {
		return nil, fmt.Errorf("marshal columnar blob payload: %w", err)
	}
	if len(raw) > maxColumnarBlobPayloadBytes {
		return nil, fmt.Errorf("columnar blob payload too large: %d > %d bytes", len(raw), maxColumnarBlobPayloadBytes)
	}
	return raw, nil
}

// buildColumns writes vals[i], the value of stream ids[i], into the columns of
// an LLOColumnarBlobPayloadProto and leaves its header fields unset. ids must
// be strictly ascending. Timestamps are stored as deltas from base. Blobs and
// the precursor both build their columns here.
func buildColumns(ids []llotypes.StreamID, vals []protocol.StreamValue, base uint64) (*protocol.LLOColumnarBlobPayloadProto, error) {
	pb := &protocol.LLOColumnarBlobPayloadProto{
		StreamIDGaps: make([]uint32, len(ids)),
		Kinds:        make([]byte, len(ids)),
		Exponents:    make([]int32, 0, len(ids)),
		Coefficients: make([]int64, 0, len(ids)),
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
		switch v := vals[i].(type) {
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
			// base costs a byte or two.
			pb.TimestampDeltas = append(pb.TimestampDeltas, int64(v.ObservedAtNanoseconds-base)) //nolint:gosec // G115 wraps on purpose
		default:
			return nil, fmt.Errorf("stream %d: unsupported stream value type %T", id, v)
		}
		if err != nil {
			return nil, err
		}
	}
	return pb, nil
}

// decodeColumnarBlobPayload decodes a marshaled LLOColumnarBlobPayloadProto
// from an untrusted peer. It applies the bounds the proto blob path applies
// and checks that the columns agree with each other.
func decodeColumnarBlobPayload(raw []byte, budget int) (blobPayloadEntry, error) {
	return decodeColumnarBlobPayloadAs(raw, budget, false)
}

// decodeColumnarBlobPayloadAs decodes like decodeColumnarBlobPayload. With
// typed set, it decodes plain decimals whose coefficients fit an int64 into
// columns (entry.cols) and only the other values into a map. Those decimals
// are nearly all of a blob and cost no allocation per value.
func decodeColumnarBlobPayloadAs(raw []byte, budget int, typed bool) (blobPayloadEntry, error) {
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
	values, cols, err := decodeColumns(pb, pb.ObservedTimestampNanoseconds, typed, protocol.MaxObservationStreamValuesLength)
	if err != nil {
		return blobPayloadEntry{}, err
	}
	return blobPayloadEntry{
		values:                 values,
		cols:                   cols,
		size:                   len(raw),
		cycleStartSeqNr:        pb.CycleStartSeqNr,
		observedTimestampNanos: pb.ObservedTimestampNanoseconds,
	}, nil
}

// decodeColumns decodes the columns of pb, which holds at most maxValues
// streams, and checks that they agree with each other. Timestamps count from
// base. With typed set, the plain decimals whose coefficients fit an int64 go
// to the returned columns and the other values to the map, as for
// decodeColumnarBlobPayloadAs. Blobs and the precursor both decode here.
func decodeColumns(pb *protocol.LLOColumnarBlobPayloadProto, base uint64, typed bool, maxValues int) (protocol.StreamValues, *decimalColumns, error) {
	n := len(pb.StreamIDGaps)
	if n > maxValues {
		return nil, nil, fmt.Errorf("columnar payload has too many stream values: %d (max %d)", n, maxValues)
	}
	if len(pb.Kinds) != n {
		return nil, nil, fmt.Errorf("columnar blob payload: %d kinds for %d streams", len(pb.Kinds), n)
	}

	ids := make([]llotypes.StreamID, n)
	id := uint64(0)
	for i, gap := range pb.StreamIDGaps {
		if i > 0 && gap == 0 {
			return nil, nil, errors.New("columnar blob payload: stream IDs not strictly ascending")
		}
		id += uint64(gap)
		if id > math.MaxUint32 {
			return nil, nil, errors.New("columnar blob payload: stream ID out of range")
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
			return nil, nil, fmt.Errorf("columnar blob payload: unknown value kind %d", k)
		}
	}
	exps, coefs := pb.Exponents, pb.Coefficients
	if len(exps) != nDecimals || len(coefs) != nDecimals {
		return nil, nil, fmt.Errorf("columnar blob payload: %d exponents and %d coefficients for %d decimals", len(exps), len(coefs), nDecimals)
	}
	if len(pb.TimestampDeltas) != nTimestamps {
		return nil, nil, fmt.Errorf("columnar blob payload: %d timestamps for %d timestamped streams", len(pb.TimestampDeltas), nTimestamps)
	}
	if len(pb.EscapedLengths) != len(pb.EscapedIndexGaps) {
		return nil, nil, errors.New("columnar blob payload: escaped indexes and lengths differ in count")
	}

	for i, c := range coefs {
		if err := checkInt64Decimal(c, exps[i]); err != nil {
			return nil, nil, err
		}
	}
	// decs holds the escaped decimals, and every decimal unless typed is set.
	// The columns of a blob without escapes need neither it nor escaped.
	var decs []decimal.Decimal
	var escaped []bool
	nEscaped := len(pb.EscapedIndexGaps)
	if nEscaped > 0 {
		decs = make([]decimal.Decimal, nDecimals)
		escaped = make([]bool, nDecimals)
	}
	// NewFromBigInt copies the coefficient, so all escapes can share this scratch space.
	var coefficient big.Int
	idx, mags := 0, pb.EscapedMagnitudes
	for i, gap := range pb.EscapedIndexGaps {
		if i > 0 && gap == 0 {
			return nil, nil, errors.New("columnar blob payload: escaped indexes not strictly ascending")
		}
		if uint64(gap) >= uint64(nDecimals-idx) {
			return nil, nil, errors.New("columnar blob payload: escaped index out of range")
		}
		idx += int(gap)
		// An escaped coefficient leaves a zero in the coefficients column.
		if coefs[idx] != 0 {
			return nil, nil, errors.New("columnar blob payload: escaped index out of range")
		}
		l := pb.EscapedLengths[i]
		neg := l < 0
		if neg {
			l = -l
		}
		if l <= 0 || l > maxColumnarMagnitudeBytes || int(l) > len(mags) {
			return nil, nil, fmt.Errorf("%w: escaped magnitude of %d bytes", protocol.ErrDecimalCoefficientOutOfRange, pb.EscapedLengths[i])
		}
		c := coefficient.SetBytes(mags[:l])
		mags = mags[l:]
		if neg {
			c.Neg(c)
		}
		if err := protocol.CheckObservedDecimalParts(int64(exps[idx]), c.BitLen()); err != nil {
			return nil, nil, err
		}
		decs[idx] = decimal.NewFromBigInt(c, exps[idx])
		escaped[idx] = true
	}
	if len(mags) != 0 {
		return nil, nil, fmt.Errorf("columnar blob payload: %d trailing escaped bytes", len(mags))
	}

	if typed && nQuotes+nTimestamps+nEscaped == 0 {
		// The unmarshaled columns become the entry's columns, with no copy.
		return nil, &decimalColumns{ids: ids, coef: coefs, exp: exps}, nil
	}

	// At half wide or more the extra indexing costs as much as a map
	// tally in BenchmarkStateTransitionWideCoefficients. Quote fields
	// count separately in nEscaped, so only use that ratio for decimals.
	if nQuotes+nTimestamps == n || (nQuotes+nTimestamps == 0 && 2*nEscaped >= n) {
		typed = false
	}
	if decs == nil {
		decs = make([]decimal.Decimal, nDecimals)
	}
	if !typed {
		for i, c := range coefs {
			if escaped == nil || !escaped[i] {
				decs[i] = decimal.New(c, exps[i])
			}
		}
	}
	// dec returns the k-th decimal. If typed is set, the unescaped decimals
	// are only in coefs, so dec builds them from it.
	dec := func(k int) decimal.Decimal {
		if typed && (escaped == nil || !escaped[k]) {
			return decimal.New(coefs[k], exps[k])
		}
		return decs[k]
	}

	// If typed is set, the plain decimals that fit an int64 go to columns.
	// The rest of the blob needs the general types and goes to a map.
	var cols *decimalColumns
	nMaps := n
	nPlain := nDecimals - 3*nQuotes
	if typed {
		// Each value outside the columns holds at least one escaped decimal,
		// a quote or a timestamp.
		nMaps = min(n, nQuotes+nTimestamps+nEscaped)
		nPlain = nMaps
		cols = &decimalColumns{
			ids:  make([]llotypes.StreamID, 0, n),
			coef: make([]int64, 0, n),
			exp:  make([]int32, 0, n),
		}
	}
	// One backing array per type instead of an allocation per value.
	plain := make([]protocol.Decimal, 0, nPlain)
	quotes := make([]protocol.Quote, 0, nQuotes)
	stamped := make([]protocol.TimestampedStreamValue, 0, nTimestamps)
	values := make(protocol.StreamValues, nMaps)
	di, ti := 0, 0
	for i, id := range ids {
		switch pb.Kinds[i] {
		case columnarKindDecimal:
			if cols != nil && (escaped == nil || !escaped[di]) {
				cols.ids = append(cols.ids, id)
				cols.coef = append(cols.coef, coefs[di])
				cols.exp = append(cols.exp, exps[di])
				di++
				continue
			}
			plain = append(plain, protocol.Decimal(dec(di)))
			values[id] = &plain[len(plain)-1]
			di++
		case columnarKindQuote:
			quotes = append(quotes, protocol.Quote{Bid: dec(di), Benchmark: dec(di + 1), Ask: dec(di + 2)})
			values[id] = &quotes[len(quotes)-1]
			di += 3
		case columnarKindTimestampedDecimal:
			plain = append(plain, protocol.Decimal(dec(di)))
			stamped = append(stamped, protocol.TimestampedStreamValue{
				ObservedAtNanoseconds: base + uint64(pb.TimestampDeltas[ti]), //nolint:gosec // G115 wraps on purpose, see the encoder
				StreamValue:           &plain[len(plain)-1],
			})
			values[id] = &stamped[len(stamped)-1]
			di++
			ti++
		}
	}

	if cols != nil {
		if len(values) > 0 {
			cols.rest = values
		}
		return nil, cols, nil
	}
	return values, nil, nil
}

// checkInt64Decimal applies the observed decimal rules to a coefficient that
// fits an int64, without building the decimal.
func checkInt64Decimal(coefficient int64, exponent int32) error {
	mag := uint64(coefficient) //nolint:gosec // G115 two's complement, negated below
	if coefficient < 0 {
		mag = -mag
	}
	return protocol.CheckObservedDecimalParts(int64(exponent), bits.Len64(mag))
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
