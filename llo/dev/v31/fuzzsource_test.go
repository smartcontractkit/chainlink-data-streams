package llo

import (
	"encoding/binary"
	"fmt"
	"math/big"

	"github.com/shopspring/decimal"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// fuzzSource turns fuzz input into choices. Once the input runs out every
// choice is zero, so a short input still describes a whole case and the
// fuzzer's mutations of one byte move one choice.
type fuzzSource struct{ b []byte }

func (s *fuzzSource) byte() byte {
	if len(s.b) == 0 {
		return 0
	}
	c := s.b[0]
	s.b = s.b[1:]
	return c
}

func (s *fuzzSource) intn(n int) int {
	if n <= 1 {
		return 0
	}
	if n <= 256 {
		return int(s.byte()) % n
	}
	return int(s.uint16()) % n
}

func (s *fuzzSource) uint16() uint16 { return uint16(s.byte())<<8 | uint16(s.byte()) }

func (s *fuzzSource) bool() bool { return s.byte()&1 == 1 }

func (s *fuzzSource) bytes(n int) []byte {
	n = min(n, len(s.b))
	out := s.b[:n]
	s.b = s.b[n:]
	return out
}

func (s *fuzzSource) uint64() uint64 {
	var b [8]byte
	copy(b[:], s.bytes(8))
	return binary.BigEndian.Uint64(b[:])
}

// exponent is mostly a price's scale, sometimes at or just past the bound
// decode enforces.
func (s *fuzzSource) exponent() int32 {
	switch s.intn(8) {
	case 0:
		return int32(s.uint16()) - 1<<15 //nolint:gosec // G115 int16 range
	case 1:
		return protocol.MaxDecimalExponent - int32(s.intn(3)) + 1 //nolint:gosec // G115 bounded
	case 2:
		return -protocol.MaxDecimalExponent + int32(s.intn(3)) - 1 //nolint:gosec // G115 bounded
	default:
		return int32(s.intn(41)) - 20 //nolint:gosec // G115 bounded
	}
}

// coefficient is mostly an int64, sometimes just past it, and sometimes as
// wide as decode admits or one byte wider.
func (s *fuzzSource) coefficient() *big.Int {
	neg := s.bool()
	var c *big.Int
	switch s.intn(8) {
	case 0:
		c = new(big.Int).SetBytes(s.bytes(1 + s.intn(protocol.MaxDecimalCoefficientBits/8+1)))
	case 1:
		// Either side of the int64 bounds.
		c = new(big.Int).Lsh(big.NewInt(1), 63)
		c.Add(c, big.NewInt(int64(s.intn(5))-2))
	case 2:
		c = big.NewInt(int64(s.intn(4)))
	default:
		c = new(big.Int).SetUint64(s.uint64() >> s.intn(64))
	}
	if neg {
		c.Neg(c)
	}
	return c
}

// decimal is a decimal as a peer may send it. A faulty peer writing the proto
// codec can send a negative zero, because big.Int's gob decoding keeps the
// sign of a zero magnitude. No arithmetic produces one.
func (s *fuzzSource) decimal(negZero bool) decimal.Decimal {
	exp := s.exponent()
	if negZero && s.intn(16) == 0 {
		return negativeZero(exp)
	}
	return decimal.NewFromBigInt(s.coefficient(), exp)
}

// streamValue is any value the codecs carry, or nil.
func (s *fuzzSource) streamValue(negZero bool) protocol.StreamValue {
	switch s.intn(12) {
	case 0:
		return nil
	case 1:
		return &protocol.Quote{Bid: s.decimal(negZero), Benchmark: s.decimal(negZero), Ask: s.decimal(negZero)}
	case 2:
		return &protocol.TimestampedStreamValue{ObservedAtNanoseconds: s.uint64(), StreamValue: protocol.ToDecimal(s.decimal(negZero))}
	default:
		return protocol.ToDecimal(s.decimal(negZero))
	}
}

// streamID is mostly dense and small, sometimes anywhere in the uint32 range.
func (s *fuzzSource) streamID() llotypes.StreamID {
	if s.intn(16) == 0 {
		return llotypes.StreamID(uint32(s.uint64())) //nolint:gosec // G115 truncates on purpose
	}
	return llotypes.StreamID(1 + s.intn(64)) //nolint:gosec // G115 bounded
}

// streamValues returns up to maxValues values.
func (s *fuzzSource) streamValues(maxValues int, negZero bool) protocol.StreamValues {
	n := s.intn(maxValues + 1)
	sv := make(protocol.StreamValues, n)
	for range n {
		sv[s.streamID()] = s.streamValue(negZero)
	}
	return sv
}

// exactValues renders values so that two maps compare equal only if every
// value has the same type, coefficient (sign of zero included), exponent
// and timestamp.
func exactValues(sv protocol.StreamValues) map[llotypes.StreamID]string {
	out := make(map[llotypes.StreamID]string, len(sv))
	for id, v := range sv {
		if v == nil {
			out[id] = "nil"
			continue
		}
		b, err := v.MarshalBinary()
		if err != nil {
			out[id] = "error: " + err.Error()
			continue
		}
		out[id] = fmt.Sprintf("%T %x", v, b)
	}
	return out
}

// negativeZero is a zero with the sign bit set, as big.Int's gob decoding
// produces from a peer's bytes.
func negativeZero(exp int32) decimal.Decimal {
	b := binary.BigEndian.AppendUint32(nil, uint32(exp)) //nolint:gosec // G115 two's complement, as decimal writes it
	// big.Int's gob version 1, with the sign bit set and no magnitude.
	b = append(b, 1<<1|1)
	var d decimal.Decimal
	if err := d.UnmarshalBinary(b); err != nil {
		panic(err)
	}
	return d
}
