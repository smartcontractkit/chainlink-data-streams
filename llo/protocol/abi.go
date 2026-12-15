package protocol

import (
	"errors"
	"fmt"
	"math/big"
	"sync/atomic"

	"github.com/goccy/go-json"
	"github.com/shopspring/decimal"

	"github.com/smartcontractkit/chainlink-data-streams/llo/ubig"
)

// ABIZeroBytes is the ABI type that packed encoding emits as no bytes, so any
// value is encodable under it. Padded encoding does not accept it.
const ABIZeroBytes = "bytes0"

// SolidityInt is a Solidity integer type, uintN or intN with N a multiple of 8
// up to 256.
type SolidityInt struct {
	Name   string
	Signed bool
	Bits   uint
	min    *big.Int
	max    *big.Int
}

// solidityInts holds every Solidity integer type with its bounds computed once,
// so range checks in the state transition do no parsing.
var solidityInts = func() map[string]SolidityInt {
	m := make(map[string]SolidityInt, 64)
	one := big.NewInt(1)
	for bits := uint(8); bits <= 256; bits += 8 {
		name := fmt.Sprintf("uint%d", bits)
		m[name] = SolidityInt{
			Name: name,
			Bits: bits,
			min:  new(big.Int),
			max:  new(big.Int).Sub(new(big.Int).Lsh(one, bits), one),
		}
		name = fmt.Sprintf("int%d", bits)
		half := new(big.Int).Lsh(one, bits-1)
		m[name] = SolidityInt{
			Name:   name,
			Signed: true,
			Bits:   bits,
			min:    new(big.Int).Neg(half),
			max:    new(big.Int).Sub(half, one),
		}
	}
	return m
}()

// ParseSolidityInt returns the Solidity integer type named t.
func ParseSolidityInt(t string) (SolidityInt, error) {
	s, ok := solidityInts[t]
	if !ok {
		return SolidityInt{}, fmt.Errorf("invalid Solidity type: %s", t)
	}
	return s, nil
}

// Check returns an error when v is outside the range of s.
func (s SolidityInt) Check(v *big.Int) error {
	if !s.Signed && v.Sign() < 0 {
		return fmt.Errorf("negative value provided for unsigned type %s", s.Name)
	}
	if v.Cmp(s.min) < 0 || v.Cmp(s.max) > 0 {
		return fmt.Errorf("value %s out of range for type %s", v.String(), s.Name)
	}
	return nil
}

// CheckSolidityInt returns an error when t is not a Solidity integer type or v
// is outside its range.
func CheckSolidityInt(v *big.Int, t string) error {
	s, err := ParseSolidityInt(t)
	if err != nil {
		return err
	}
	return s.Check(v)
}

// ABIElement is the part of an ABI encoder spec that decides whether a value
// can be encoded: its type and the multiplier applied before encoding.
type ABIElement struct {
	Type       string    `json:"type"`
	Multiplier *ubig.Big `json:"multiplier"`
}

// Scale applies the multiplier to d and truncates toward zero, which is the
// integer the codecs encode. A nil multiplier is 1. A negative one flips the
// sign.
//
// Equivalent to d.Mul(multiplier).BigInt(), which computes 10^k with
// big.Int.Exp on every call.
func (e ABIElement) Scale(d decimal.Decimal) *big.Int {
	return e.scale(d.Coefficient(), d.Exponent())
}

// scale is Scale on a coefficient the caller owns, which it overwrites.
func (e ABIElement) scale(v *big.Int, exponent int32) *big.Int {
	if e.Multiplier != nil {
		v.Mul(v, e.Multiplier.ToInt())
	}
	switch exp := int64(exponent); {
	case exp > 0:
		v.Mul(v, powerOfTen(exp))
	case exp < 0:
		v.Quo(v, powerOfTen(-exp))
	}
	return v
}

// powersOfTen holds 10^k for the exponents prices and multipliers use.
var powersOfTen = func() (t [96]*big.Int) {
	t[0] = big.NewInt(1)
	for k := 1; k < len(t); k++ {
		t[k] = new(big.Int).Mul(t[k-1], big.NewInt(10))
	}
	return t
}()

// widePowersOfTen caches 10^k for the larger exponent gaps that decode
// admits, filling each entry on first use. A faulty oracle can send values
// with such gaps. Without the cache, every sort of a stream's values would
// compute the power again.
var widePowersOfTen [2*MaxDecimalExponent + 1]atomic.Pointer[big.Int]

// powerOfTen returns 10^k for k >= 0. A result from a table is shared and
// must not be written to.
func powerOfTen(k int64) *big.Int {
	if k < int64(len(powersOfTen)) {
		return powersOfTen[k]
	}
	if k >= int64(len(widePowersOfTen)) {
		return new(big.Int).Exp(big.NewInt(10), big.NewInt(k), nil)
	}
	if p := widePowersOfTen[k].Load(); p != nil {
		return p
	}
	p := new(big.Int).Exp(big.NewInt(10), big.NewInt(k), nil)
	widePowersOfTen[k].Store(p)
	return p
}

// check returns an error when the scaled d does not fit the element's type.
// packed allows ABIZeroBytes, which packed encoding emits as nothing.
func (e ABIElement) check(d decimal.Decimal, packed bool) error {
	if packed && e.Type == ABIZeroBytes {
		return nil
	}
	s, err := ParseSolidityInt(e.Type)
	if err != nil {
		return err
	}
	c := d.Coefficient()
	if e.fits(c, d.Exponent(), s) {
		return nil
	}
	return s.Check(e.scale(c, d.Exponent()))
}

// fits returns true only when the bit bound proves the scaled value fits.
// Multiplication adds at most the multiplier's bit length. Division by
// 10^k removes at least bitLen(10^k)-1 bits from a nonzero quotient.
// Division past the table truncates to zero when the product has fewer bits
// than the largest table entry. Check negative products exactly for unsigned
// types because they may truncate to zero.
func (e ABIElement) fits(c *big.Int, exponent int32, s SolidityInt) bool {
	bits := c.BitLen()
	negative := c.Sign() < 0
	if e.Multiplier != nil {
		m := e.Multiplier.ToInt()
		bits += m.BitLen()
		negative = negative != (m.Sign() < 0)
	}
	switch k := int64(exponent); {
	case k > 0:
		if k >= int64(len(powersOfTen)) {
			return false
		}
		bits += powersOfTen[k].BitLen()
	case k < 0:
		if -k >= int64(len(powersOfTen)) {
			return bits <= powersOfTen[len(powersOfTen)-1].BitLen()-1
		}
		bits -= powersOfTen[-k].BitLen() - 1
	}
	if s.Signed {
		return bits <= int(s.Bits)-1
	}
	return !negative && bits <= int(s.Bits)
}

// ABISpec is one entry of an ABI opt: a single element for a scalar value, or
// a list of elements for a composite value. JSON accepts either an object or an
// array of objects.
type ABISpec []ABIElement

// UnmarshalJSON accepts a single element or an array of elements.
func (s *ABISpec) UnmarshalJSON(data []byte) error {
	var elems []ABIElement
	if err := json.Unmarshal(data, &elems); err == nil {
		*s = elems
		return nil
	}
	var elem ABIElement
	if err := json.Unmarshal(data, &elem); err != nil {
		return fmt.Errorf("failed to unmarshal ABI spec: %w", err)
	}
	*s = ABISpec{elem}
	return nil
}

// CheckValue returns an error when the codecs cannot encode sv under s. It
// follows the encoders' layout: a Decimal takes one element, a
// TimestampedStreamValue takes two, the observation time and then the nested
// Decimal. packed selects packed encoding, which also accepts ABIZeroBytes.
func (s ABISpec) CheckValue(sv StreamValue, packed bool) error {
	switch v := sv.(type) {
	case *Decimal:
		if len(s) != 1 {
			return fmt.Errorf("expected exactly one encoder; got: %d", len(s))
		}
		if v == nil {
			return errors.New("expected non-nil *Decimal")
		}
		return s[0].check(v.Decimal(), packed)
	case *TimestampedStreamValue:
		if len(s) != 2 {
			return fmt.Errorf("expected exactly two encoders for *protocol.TimestampedStreamValue; got: %d", len(s))
		}
		if v == nil {
			return errors.New("expected non-nil *TimestampedStreamValue")
		}
		if err := s[0].check(decimal.NewFromBigInt(new(big.Int).SetUint64(v.ObservedAtNanoseconds), 0), packed); err != nil {
			return fmt.Errorf("observation timestamp: %w", err)
		}
		d, ok := v.StreamValue.(*Decimal)
		if !ok || d == nil {
			return fmt.Errorf("nested value must be a non-nil *protocol.Decimal; got: %T", v.StreamValue)
		}
		if err := s[1].check(d.Decimal(), packed); err != nil {
			return fmt.Errorf("nested value: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("unhandled type; supported types are: *protocol.Decimal or *protocol.TimestampedStreamValue; got: %T", sv)
	}
}
