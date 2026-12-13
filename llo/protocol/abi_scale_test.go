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
	f.Add([]byte{0x01}, int32(0), int64(1), true, uint8(23), true)
	f.Add([]byte{0xff, 0xff}, int32(-18), int64(-1), false, uint8(0), false)
	f.Add([]byte{0x7f, 0xff, 0xff, 0xff}, int32(5), int64(0), true, uint8(3), true)
	f.Add([]byte{0x80}, int32(-1), int64(10), true, uint8(0), true)
	f.Fuzz(func(t *testing.T, coef []byte, exp int32, mult int64, hasMult bool, width uint8, signed bool) {
		if len(coef) > 64 {
			return
		}
		c := new(big.Int).SetBytes(coef)
		if exp&1 != 0 && len(coef) > 0 && coef[0]&0x80 != 0 {
			c.Neg(c)
		}
		exp %= 200
		e := ABIElement{}
		if hasMult {
			e.Multiplier = ubig.NewI(mult)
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
	int8T, _ := ParseSolidityInt("int8")
	uint8T, _ := ParseSolidityInt("uint8")
	int192T, _ := ParseSolidityInt("int192")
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
		// A negative fraction truncates to 0, which uint8 holds; fits leaves
		// that to the exact check.
		{ABIElement{}, -5, -1, uint8T, false},
		{ABIElement{Multiplier: ubig.NewI(-1)}, 5, 0, uint8T, false},
		{ABIElement{Multiplier: ubig.NewI(-1)}, -5, 0, uint8T, true},
		{ABIElement{}, 1, 96, int192T, false},
		{ABIElement{}, 1, -96, int192T, false},
		{ABIElement{}, 1, -2147483648, int192T, false},
	}
	for _, tc := range cases {
		c := big.NewInt(tc.coef)
		require.Equal(t, tc.fits, tc.e.fits(c, tc.exp, tc.s), "%d e%d %v %s", tc.coef, tc.exp, tc.e.Multiplier, tc.s.Name)
		if tc.fits {
			require.NoError(t, tc.s.Check(tc.e.Scale(decimal.NewFromBigInt(c, tc.exp))))
		}
	}
}
