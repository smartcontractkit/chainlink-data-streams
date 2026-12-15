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

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// payloadCodecColumnar frames a blob payload in the columnar layout described
// at encodeColumnarBlobPayload instead of LLOBlobPayloadProto. A blob carries
// the layout compressed: the codec byte, then a zstd frame of everything after
// it (blobEncoder.compressColumnar).
//
// Only blobs may use it. Each node decodes blobs on its own and never digests
// them, so their bytes need not match across oracles. That lets a node pick
// the codec it writes. The precursor and KV records are consensus bytes, and
// decodeFramedPayload rejects this codec for them.
//
// A peer that predates this codec rejects the whole observation that cites
// such a blob. Writers may therefore switch only once every oracle can decode
// it. OffchainConfig.AllowColumnarBlobs gates acceptance for the DON.
const payloadCodecColumnar byte = 2

// columnarVersion is the layout version. A reader rejects any other, so a
// layout change is a new version, never a reinterpretation of this one.
const columnarVersion = 1

// Value kinds, one byte per stream in the kinds column.
const (
	columnarKindDecimal            byte = 0
	columnarKindQuote              byte = 1 // bid, benchmark, ask
	columnarKindTimestampedDecimal byte = 2
)

// maxColumnarMagnitudeBytes bounds an escaped mantissa's length prefix before
// the decoder reads it. It only sizes the read: protocol.CheckObservedDecimalParts
// applies the coefficient bound itself, as the proto codec's decode does.
const maxColumnarMagnitudeBytes = (protocol.MaxDecimalCoefficientBits + 7) / 8

// checkInt64Decimal applies the observed decimal rules to a coefficient that
// fits an int64, without building the decimal.
func checkInt64Decimal(coefficient int64, exponent int32) error {
	mag := uint64(coefficient) //nolint:gosec // G115 two's complement, negated below
	if coefficient < 0 {
		mag = -mag
	}
	return protocol.CheckObservedDecimalParts(int64(exponent), bits.Len64(mag))
}

var errColumnarTruncated = errors.New("columnar blob payload: truncated or malformed varint")

// encodeColumnarBlobPayload writes stream values as a framed columnar blob
// payload:
//
//	codec       byte   payloadCodecColumnar
//	version     uvarint
//	cycleStart  uvarint  LLOBlobPayloadProto.CycleStartSeqNr
//	observedAt  uvarint  LLOBlobPayloadProto.ObservedTimestampNanoseconds
//	n           uvarint  number of streams
//	ids         n × uvarint, ascending: the first ID, then the gap to each next
//	kinds       uvarint run count, then per run: kind byte, uvarint length
//	exponents   one uvarint header per decimal (below)
//	mantissas   one entry per decimal: zigzag varint of the coefficient, or,
//	            when escaped, a zigzag varint of ±(magnitude length) followed
//	            by the big-endian magnitude
//	timestamps  one zigzag varint per timestamped stream, relative to observedAt
//
// The values go in column by column, not stream by stream. For these four
// streams
//
//	stream  value                 kind  decimals              timestamp
//	     3  101.25                D     10125e-2
//	     7  99.50                 D      9950e-2
//	     8  quote 1.01 1.02 1.03  Q       101e-2 102e-2 103e-2
//	    12  7, read 2 ms earlier  T         7e0               observedAt-2ms
//
// each stream adds to ids and kinds, each decimal to exponents and mantissas,
// and each timestamped value to timestamps. D, Q and T are the kinds 0, 1 and
// 2:
//
//	ids         3 +4 +1 +4
//	kinds       [D ×2] [Q ×1] [T ×1]
//	exponents   -2 -2 -2 -2 -2 0
//	mantissas   10125 9950 101 102 103 7
//	timestamps  -2000000
//
// With cycleStart 41 and observedAt 1.7e18, that is 47 bytes before compression:
//
//	02                          codec
//	01                          version
//	29                          cycleStart
//	80 80 a8 b1 e3 9f e7 cb 17  observedAt
//	04                          n
//	03 04 01 04                 ids
//	03 00 02 01 01 02 01        kinds: 3 runs of kind, length
//	06 06 06 06 06 00           exponents: one header each
//	9a 9e 01 bc 9b 01 ca 01     mantissas
//	cc 01 ce 01 0e
//	ff 91 f4 01                 timestamps
//
// A decimal's exponent header, and an escaped mantissa:
//
//	+------------------+---------+    +--------------+----------------------+
//	| zigzag(exponent) | escaped |    | zigzag(±len) | magnitude, len bytes |
//	+------------------+---------+    +--------------+----------------------+
//	                     low bit                       big-endian
//
// The length carries the coefficient's sign. -2 zigzags to 3, so an unescaped
// -2 has the header 3<<1 = 0x06.
//
// A Decimal contributes one decimal, a Quote three (bid, benchmark, ask) and a
// timestamped decimal one plus a timestamp. Kinds are run-length coded, since a
// DON's streams are nearly all plain decimals. The varints are most of the
// saving over proto plus zstd: a price's coefficient rarely needs more than
// eight bytes. A blob compresses the layout as well
// (blobEncoder.compressColumnar).
//
// Exponents are written as they are, never normalized, so a value decodes to
// the original scale. A signed zero from a hand-built protobuf becomes zero.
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
	slices.Sort(ids)

	kinds := make([]byte, len(ids))
	decs := make([]decimal.Decimal, 0, len(ids))
	var timestamps []uint64
	for i, id := range ids {
		switch v := sv[id].(type) {
		case *protocol.Decimal:
			if v == nil {
				return nil, fmt.Errorf("stream %d: %w", id, protocol.ErrNilStreamValue)
			}
			kinds[i] = columnarKindDecimal
			decs = append(decs, v.Decimal())
		case *protocol.Quote:
			if v == nil {
				return nil, fmt.Errorf("stream %d: %w", id, protocol.ErrNilStreamValue)
			}
			kinds[i] = columnarKindQuote
			decs = append(decs, v.Bid, v.Benchmark, v.Ask)
		case *protocol.TimestampedStreamValue:
			if v == nil {
				return nil, fmt.Errorf("stream %d: %w", id, protocol.ErrNilStreamValue)
			}
			inner, ok := v.StreamValue.(*protocol.Decimal)
			if !ok || inner == nil {
				return nil, fmt.Errorf("stream %d: a timestamped value must wrap a decimal, got %T", id, v.StreamValue)
			}
			kinds[i] = columnarKindTimestampedDecimal
			decs = append(decs, inner.Decimal())
			timestamps = append(timestamps, v.ObservedAtNanoseconds)
		default:
			return nil, fmt.Errorf("stream %d: unsupported stream value type %T", id, v)
		}
	}

	coefficients := make([]*big.Int, len(decs))
	b := make([]byte, 0, 16+3*len(ids)+10*len(decs)+5*len(timestamps))
	b = append(b, payloadCodecColumnar)
	b = binary.AppendUvarint(b, columnarVersion)
	b = binary.AppendUvarint(b, cycleStartSeqNr)
	b = binary.AppendUvarint(b, observedTimestampNanos)
	b = binary.AppendUvarint(b, uint64(len(ids)))
	prev := uint64(0)
	for _, id := range ids {
		b = binary.AppendUvarint(b, uint64(id)-prev)
		prev = uint64(id)
	}
	b = appendKindRuns(b, kinds)
	for i, d := range decs {
		exp := d.Exponent()
		c := d.Coefficient()
		if err := protocol.CheckObservedDecimalParts(int64(exp), c.BitLen()); err != nil {
			return nil, err
		}
		coefficients[i] = c
		h := zigzag64(int64(exp)) << 1
		if !c.IsInt64() {
			h |= 1
		}
		b = binary.AppendUvarint(b, h)
	}
	for _, c := range coefficients {
		if c.IsInt64() {
			b = binary.AppendVarint(b, c.Int64())
			continue
		}
		mag := c.Bytes()
		l := int64(len(mag))
		if c.Sign() < 0 {
			l = -l
		}
		b = binary.AppendVarint(b, l)
		b = append(b, mag...)
	}
	for _, ts := range timestamps {
		// The reader adds the wrapped difference back modulo 2^64, which
		// restores every timestamp exactly. A timestamp close to observedAt
		// costs a byte or two.
		b = binary.AppendVarint(b, int64(ts-observedTimestampNanos)) //nolint:gosec // G115 wraps on purpose
	}

	if len(b) > MaxBlobPayloadBytes {
		return nil, fmt.Errorf("framed blob payload too large: %d bytes", len(b))
	}
	return b, nil
}

func appendKindRuns(b, kinds []byte) []byte {
	runs := 0
	for i := range kinds {
		if i == 0 || kinds[i] != kinds[i-1] {
			runs++
		}
	}
	b = binary.AppendUvarint(b, uint64(runs))
	for i := 0; i < len(kinds); {
		j := i + 1
		for j < len(kinds) && kinds[j] == kinds[i] {
			j++
		}
		b = append(b, kinds[i])
		b = binary.AppendUvarint(b, uint64(j-i))
		i = j
	}
	return b
}

// columnarReader consumes a columnar payload. The first failure sticks, so a
// decode loop checks err once per column rather than once per varint.
type columnarReader struct {
	b   []byte
	err error
}

// uvarint handles the one-byte case, which covers most IDs and exponent
// headers, in a function small enough to inline into the decode loops. The
// fast path needs no error check. A failure empties the buffer, so every later
// read takes the slow path.
func (r *columnarReader) uvarint() uint64 {
	if b := r.b; len(b) > 0 && b[0] < 0x80 {
		r.b = b[1:]
		return uint64(b[0])
	}
	return r.uvarintSlow()
}

func (r *columnarReader) uvarintSlow() uint64 {
	if r.err != nil {
		return 0
	}
	v, k := binary.Uvarint(r.b)
	// The encoder never ends a varint with a zero byte, which would only pad
	// the value. Refusing one gives each value a single encoding.
	if k <= 0 || (k > 1 && r.b[k-1] == 0) {
		r.fail()
		return 0
	}
	r.b = r.b[k:]
	return v
}

func (r *columnarReader) fail() {
	r.err = errColumnarTruncated
	r.b = nil
}

// varint reads a zigzag varint, as binary.AppendVarint writes it.
func (r *columnarReader) varint() int64 { return unzigzag64(r.uvarint()) }

func (r *columnarReader) bytes(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || n > len(r.b) {
		r.fail()
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

// decodeColumnarBlobPayload decodes a columnar blob payload from an untrusted
// peer, starting after the codec byte.
//
// It applies the same bounds as the proto path. Each count is checked against
// the bytes left before anything is allocated for it.
func decodeColumnarBlobPayload(body []byte, budget int) (blobPayloadEntry, error) {
	return decodeColumnarBlobPayloadAs(body, budget, false)
}

// decodeColumnarBlobPayloadAs decodes like decodeColumnarBlobPayload. With
// typed set, it decodes plain decimals whose coefficients fit an int64 into
// columns (entry.cols) and only the other values into a map. Those decimals
// are nearly all of a blob and cost no allocation per value.
func decodeColumnarBlobPayloadAs(body []byte, budget int, typed bool) (blobPayloadEntry, error) {
	if len(body) > budget {
		return blobPayloadEntry{}, fmt.Errorf("decompressed blob payload too large: %d > %d bytes", len(body), budget)
	}
	r := &columnarReader{b: body}
	if v := r.uvarint(); r.err == nil && v != columnarVersion {
		return blobPayloadEntry{}, fmt.Errorf("columnar blob payload: unsupported version %d", v)
	}
	cycleStartSeqNr := r.uvarint()
	observedAt := r.uvarint()
	n := r.uvarint()
	if r.err != nil {
		return blobPayloadEntry{}, r.err
	}
	if cycleStartSeqNr == 0 {
		return blobPayloadEntry{}, errors.New("blob payload carries no cycle start seqNr")
	}
	if n > protocol.MaxObservationStreamValuesLength {
		return blobPayloadEntry{}, fmt.Errorf("blob payload has too many stream values: %d (max %d)", n, protocol.MaxObservationStreamValuesLength)
	}
	// Each stream costs at least an ID byte, an exponent byte and a mantissa
	// byte.
	if n > uint64(len(r.b))/3 {
		return blobPayloadEntry{}, errColumnarTruncated
	}

	ids := make([]llotypes.StreamID, n)
	prev := uint64(0)
	for i := range ids {
		gap := r.uvarint()
		if i > 0 && gap == 0 {
			return blobPayloadEntry{}, errors.New("columnar blob payload: stream IDs not strictly ascending")
		}
		prev += gap
		if prev > math.MaxUint32 || prev < gap {
			return blobPayloadEntry{}, errors.New("columnar blob payload: stream ID out of range")
		}
		ids[i] = llotypes.StreamID(prev)
	}
	kinds := make([]byte, 0, n)
	nDecimals, nTimestamps, nQuotes := 0, 0, 0
	runs := r.uvarint()
	if r.err == nil && (runs > n || (n > 0 && runs == 0)) {
		return blobPayloadEntry{}, fmt.Errorf("columnar blob payload: %d kind runs for %d streams", runs, n)
	}
	for i := range runs {
		k := r.bytes(1)
		length := r.uvarint()
		if r.err != nil {
			return blobPayloadEntry{}, r.err
		}
		if length == 0 || length > n-uint64(len(kinds)) {
			return blobPayloadEntry{}, errors.New("columnar blob payload: kind runs do not cover the streams")
		}
		if i > 0 && k[0] == kinds[len(kinds)-1] {
			return blobPayloadEntry{}, errors.New("columnar blob payload: a kind run continues the one before it")
		}
		l := int(length) //nolint:gosec // G115 bounded by n
		switch k[0] {
		case columnarKindDecimal:
			nDecimals += l
		case columnarKindQuote:
			nDecimals += 3 * l
			nQuotes += l
		case columnarKindTimestampedDecimal:
			nDecimals += l
			nTimestamps += l
		default:
			return blobPayloadEntry{}, fmt.Errorf("columnar blob payload: unknown value kind %d", k[0])
		}
		for range l {
			kinds = append(kinds, k[0])
		}
	}
	if r.err != nil {
		return blobPayloadEntry{}, r.err
	}
	if uint64(len(kinds)) != n {
		return blobPayloadEntry{}, errors.New("columnar blob payload: kind runs do not cover the streams")
	}
	// Each decimal costs at least one exponent byte and one mantissa byte.
	if nDecimals > len(r.b)/2 {
		return blobPayloadEntry{}, errColumnarTruncated
	}

	exps := make([]int32, nDecimals)
	escaped := make([]bool, nDecimals)
	nEscaped := 0
	for i := range exps {
		h := r.uvarint()
		e := unzigzag64(h >> 1)
		// A zero-bit coefficient passes the coefficient rules, so this applies
		// the exponent rules before the conversion. Each coefficient is
		// checked with its exponent below.
		if err := protocol.CheckObservedDecimalParts(e, 0); err != nil {
			return blobPayloadEntry{}, err
		}
		exps[i] = int32(e) //nolint:gosec // G115 bounded by CheckObservedDecimalParts
		if h&1 == 1 {
			escaped[i] = true
			nEscaped++
		}
	}

	if typed && nQuotes+nTimestamps+nEscaped == 0 {
		coef := make([]int64, nDecimals)
		for i := range coef {
			coef[i] = r.varint()
			if err := checkInt64Decimal(coef[i], exps[i]); err != nil {
				return blobPayloadEntry{}, err
			}
		}
		if r.err != nil {
			return blobPayloadEntry{}, r.err
		}
		if len(r.b) != 0 {
			return blobPayloadEntry{}, fmt.Errorf("columnar blob payload: %d trailing bytes", len(r.b))
		}
		return blobPayloadEntry{
			cols:                   &decimalColumns{ids: ids, coef: coef, exp: exps},
			size:                   len(body),
			cycleStartSeqNr:        cycleStartSeqNr,
			observedTimestampNanos: observedAt,
		}, nil
	}

	// At half wide or more the extra indexing costs as much as a map
	// tally in BenchmarkStateTransitionWideCoefficients. Quote fields
	// count separately in nEscaped, so only use that ratio for decimals.
	if nQuotes+nTimestamps == int(n) || (nQuotes+nTimestamps == 0 && 2*nEscaped >= int(n)) {
		typed = false
	}

	// If typed is set, the plain decimals that fit an int64 still go to
	// columns. The rest of the blob needs the general types and goes to a
	// map.
	var raw []int64
	if typed {
		raw = make([]int64, nDecimals)
	}
	decs := make([]decimal.Decimal, nDecimals)
	for i := range decs {
		if !escaped[i] {
			v := r.varint()
			if err := checkInt64Decimal(v, exps[i]); err != nil {
				return blobPayloadEntry{}, err
			}
			if raw != nil {
				raw[i] = v
			} else {
				decs[i] = decimal.New(v, exps[i])
			}
			continue
		}
		l := r.varint()
		// Range-check before negating: -MinInt64 is still negative.
		if l == 0 || l < -maxColumnarMagnitudeBytes || l > maxColumnarMagnitudeBytes {
			if r.err != nil {
				break
			}
			return blobPayloadEntry{}, fmt.Errorf("%w: escaped magnitude of %d bytes, expected 1 to %d", protocol.ErrDecimalCoefficientOutOfRange, l, maxColumnarMagnitudeBytes)
		}
		neg := l < 0
		if neg {
			l = -l
		}
		mag := r.bytes(int(l))
		c := new(big.Int).SetBytes(mag)
		if neg {
			c.Neg(c)
		}
		// The encoder escapes exactly the coefficients outside an int64, with
		// no leading zero byte. Refusing any other form gives each value one
		// encoding.
		if r.err == nil && (c.IsInt64() || mag[0] == 0) {
			return blobPayloadEntry{}, fmt.Errorf("%w: escaped coefficient %s is not in its shortest form", protocol.ErrDecimalCoefficientOutOfRange, c)
		}
		if err := protocol.CheckObservedDecimalParts(int64(exps[i]), c.BitLen()); err != nil {
			return blobPayloadEntry{}, err
		}
		decs[i] = decimal.NewFromBigInt(c, exps[i])
	}
	timestamps := make([]uint64, nTimestamps)
	for i := range timestamps {
		timestamps[i] = observedAt + uint64(r.varint()) //nolint:gosec // G115 wraps on purpose, see the encoder
	}
	if r.err != nil {
		return blobPayloadEntry{}, r.err
	}
	if len(r.b) != 0 {
		return blobPayloadEntry{}, fmt.Errorf("columnar blob payload: %d trailing bytes", len(r.b))
	}

	var cols *decimalColumns
	nMaps := n
	if typed {
		// Each value outside the columns holds at least one escaped decimal,
		// a quote or a timestamp.
		nMaps = min(n, uint64(nQuotes+nTimestamps+nEscaped)) //nolint:gosec // G115 non-negative counts
		cols = &decimalColumns{
			ids:  make([]llotypes.StreamID, 0, n),
			coef: make([]int64, 0, n),
			exp:  make([]int32, 0, n),
		}
	}
	// One backing array per type instead of an allocation per value.
	nPlain := nDecimals - 3*nQuotes
	if typed {
		nPlain = int(nMaps) //nolint:gosec // G115 bounded by n
	}
	plain := make([]protocol.Decimal, 0, nPlain)
	quotes := make([]protocol.Quote, 0, nQuotes)
	stamped := make([]protocol.TimestampedStreamValue, 0, nTimestamps)
	// dec returns the k-th decimal. If typed is set, the unescaped decimals
	// are only in raw, so dec builds them from it.
	dec := func(k int) decimal.Decimal {
		if raw != nil && !escaped[k] {
			return decimal.New(raw[k], exps[k])
		}
		return decs[k]
	}
	values := make(protocol.StreamValues, nMaps)
	di, ti := 0, 0
	for i, id := range ids {
		switch kinds[i] {
		case columnarKindDecimal:
			if cols != nil && !escaped[di] {
				cols.ids = append(cols.ids, id)
				cols.coef = append(cols.coef, raw[di])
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
				ObservedAtNanoseconds: timestamps[ti],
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
		return blobPayloadEntry{
			cols:                   cols,
			size:                   len(body),
			cycleStartSeqNr:        cycleStartSeqNr,
			observedTimestampNanos: observedAt,
		}, nil
	}
	return blobPayloadEntry{
		values:                 values,
		size:                   len(body),
		cycleStartSeqNr:        cycleStartSeqNr,
		observedTimestampNanos: observedAt,
	}, nil
}

func zigzag64(v int64) uint64 { return uint64(v<<1) ^ uint64(v>>63) } //nolint:gosec // G115 zigzag

func unzigzag64(u uint64) int64 { return int64(u>>1) ^ -int64(u&1) } //nolint:gosec // G115 zigzag

// compressColumnar turns a payload from encodeColumnarBlobPayload
// into the form a blob carries. The varints shrink each value on its own, and
// zstd then removes what values share, such as repeated exponent headers.
func (e *blobEncoder) compressColumnar(payload []byte) ([]byte, error) {
	if len(payload) == 0 || payload[0] != payloadCodecColumnar {
		return nil, errors.New("not a columnar blob payload")
	}
	enc, err := e.encoder()
	if err != nil {
		return nil, err
	}
	out := enc.EncodeAll(payload[1:], []byte{payloadCodecColumnar})
	if len(out) > MaxBlobPayloadBytes {
		return nil, fmt.Errorf("framed blob payload too large: %d bytes", len(out))
	}
	return out, nil
}

// decompressColumnarBlobPayload reverses blobEncoder.compressColumnar for a
// blob from an untrusted peer, starting after the codec byte. It returns what
// decodeColumnarBlobPayload reads, no larger than budget.
func decompressColumnarBlobPayload(frame []byte, budget int) ([]byte, error) {
	budget = min(budget, maxDecompressedBlobPayloadBytes)
	if budget <= 0 {
		return nil, errors.New("blob payload budget exhausted")
	}
	return decompressFrame(frame, budget, "columnar blob payload")
}
