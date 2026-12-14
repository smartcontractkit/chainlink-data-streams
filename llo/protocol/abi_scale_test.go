package protocol

import (
	"math/big"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-data-streams/llo/ubig"
)

// Scale must give exactly what multiplying as decimals and truncating gave,
// also for exponents past the table and for negative values. Truncation is
// toward zero.
func TestABIElement_ScaleMatchesDecimalMul(t *testing.T) {
	reference := func(e ABIElement, d decimal.Decimal) *big.Int {
		if e.Multiplier == nil {
			return d.BigInt()
		}
		return d.Mul(decimal.NewFromBigInt(e.Multiplier.ToInt(), 0)).BigInt()
	}
	multipliers := []*ubig.Big{nil, ubig.NewI(0), ubig.NewI(1), ubig.NewI(-1), ubig.NewI(1_000_000_000_000_000_000), ubig.NewI(-7)}
	exponents := []int32{0, 1, -1, -8, -18, -30, 5, 18, 95, 96, -95, -96, -97, 120, -150, -1000}
	rng := rand.New(rand.NewPCG(3, 4))
	for i := range 5000 {
		bits := 1 + rng.IntN(200)
		coef := new(big.Int).Lsh(big.NewInt(1), uint(bits))
		coef.Sub(coef, big.NewInt(rng.Int64N(1<<40)))
		if rng.IntN(2) == 0 {
			coef.Neg(coef)
		}
		if rng.IntN(10) == 0 {
			coef.SetInt64(rng.Int64N(2000) - 1000)
		}
		d := decimal.NewFromBigInt(coef, exponents[i%len(exponents)])
		e := ABIElement{Type: "int192", Multiplier: multipliers[rng.IntN(len(multipliers))]}
		require.Equal(t, 0, reference(e, d).Cmp(e.Scale(d)), "coef %s exp %d multiplier %v", coef, d.Exponent(), e.Multiplier)
	}
	require.Equal(t, int64(0), ABIElement{}.Scale(decimal.Decimal{}).Int64(), "zero value decimal")
}

// fits may only accept what the exact check accepts.
func FuzzABIElement_fits(f *testing.F) {
	f.Add([]byte{0x01}, false, int32(0), []byte{0x01}, false, true, uint8(23), true)
	f.Add([]byte{0xff, 0xff}, true, int32(-18), []byte{0x01}, true, false, uint8(0), false)
	f.Add([]byte{0x7f, 0xff, 0xff, 0xff}, false, int32(5), []byte{}, false, true, uint8(3), true)
	f.Add([]byte{0x80}, true, int32(0), []byte{0x0c, 0x9f, 0x2c, 0x9c, 0xd0, 0x46, 0x74, 0xed, 0xea, 0x40, 0x00, 0x00, 0x00}, false, true, uint8(0), true)
	f.Add([]byte{0xff}, false, int32(-120), []byte{0x01}, false, false, uint8(0), false)
	f.Fuzz(func(t *testing.T, coef []byte, negCoef bool, exp int32, mult []byte, negMult bool, hasMult bool, width uint8, signed bool) {
		if len(coef) > 64 || len(mult) > 32 {
			return
		}
		c := new(big.Int).SetBytes(coef)
		if negCoef {
			c.Neg(c)
		}
		exp %= 200
		e := ABIElement{}
		if hasMult {
			m := new(big.Int).SetBytes(mult)
			if negMult {
				m.Neg(m)
			}
			e.Multiplier = ubig.New(m)
		}
		name := "uint"
		if signed {
			name = "int"
		}
		s, err := ParseSolidityInt(name + strconv.Itoa(8*(1+int(width)%32)))
		require.NoError(t, err)
		if e.fits(c, exp, s) {
			require.NoError(t, s.Check(e.Scale(decimal.NewFromBigInt(c, exp))), "coef %s exp %d multiplier %v type %s", c, exp, e.Multiplier, s.Name)
		}
	})
}

func TestABIElement_fitsBounds(t *testing.T) {
	int8T, err := ParseSolidityInt("int8")
	require.NoError(t, err)
	uint8T, err := ParseSolidityInt("uint8")
	require.NoError(t, err)
	int192T, err := ParseSolidityInt("int192")
	require.NoError(t, err)
	cases := []struct {
		e    ABIElement
		coef int64
		exp  int32
		s    SolidityInt
		fits bool
	}{
		// A price of 1e8 dollars at 18 decimals needs about 87 bits.
		{ABIElement{Multiplier: ubig.NewI(1_000_000_000_000_000_000)}, 10_000_000_000, -2, int192T, true},
		{ABIElement{}, 127, 0, int8T, true},
		{ABIElement{}, -127, 0, int8T, true},
		// -128 fits int8, but its 8 bits do not prove it.
		{ABIElement{}, -128, 0, int8T, false},
		{ABIElement{}, 255, 0, uint8T, true},
		{ABIElement{}, 256, 0, uint8T, false},
		// A negative fraction truncates to 0, which uint8 holds. fits leaves
		// that to the exact check.
		{ABIElement{}, -5, -1, uint8T, false},
		{ABIElement{Multiplier: ubig.NewI(-1)}, 5, 0, uint8T, false},
		{ABIElement{Multiplier: ubig.NewI(-1)}, -5, 0, uint8T, true},
		{ABIElement{}, 1, 96, int192T, false},
		// Past the table, a product shorter than 10^95 truncates to 0.
		{ABIElement{}, 1, -96, int192T, true},
		{ABIElement{}, -1, -96, uint8T, true},
		{ABIElement{}, 1, -2147483648, int192T, true},
		{ABIElement{Multiplier: ubig.NewI(1_000_000_000_000_000_000)}, 1 << 62, -200, int8T, true},
	}
	for _, tc := range cases {
		c := big.NewInt(tc.coef)
		require.Equal(t, tc.fits, tc.e.fits(c, tc.exp, tc.s), "%d e%d %v %s", tc.coef, tc.exp, tc.e.Multiplier, tc.s.Name)
		// Scaling by 10^2147483648 does not finish. Decode limits exponents to
		// MaxDecimalExponent, so verify exactly only within that limit.
		if tc.fits && tc.exp >= -MaxDecimalExponent {
			require.NoError(t, tc.s.Check(tc.e.Scale(decimal.NewFromBigInt(c, tc.exp))))
		}
	}
}
