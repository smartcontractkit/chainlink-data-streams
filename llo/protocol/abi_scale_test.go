package protocol

import (
	"math/big"
	"math/rand/v2"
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
