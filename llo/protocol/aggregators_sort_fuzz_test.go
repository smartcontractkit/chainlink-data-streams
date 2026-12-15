package protocol

import (
	"math/big"
	"slices"
	"sort"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// fuzzSortDecimals reads decimals from data, two or three bytes each. Most
// are small coefficients at a few scales, so that values tie across scales.
// Some are negative zeros, which only a hand-made proto value carries, or wide
// values at the exponent bounds.
func fuzzSortDecimals(data []byte) []decimal.Decimal {
	var ds []decimal.Decimal
	for len(data) >= 2 && len(ds) < 64 {
		k, v := data[0], data[1]
		data = data[2:]
		exp := -int32(k>>4) % 4
		switch k & 0xf {
		case 0:
			ds = append(ds, negativeZeroDecimal(exp))
		case 1:
			if len(data) == 0 {
				return ds
			}
			c := new(big.Int).Lsh(big.NewInt(int64(int8(v))), uint(data[0])%MaxDecimalCoefficientBits)
			ds = append(ds, decimal.NewFromBigInt(c, int32(data[0]>>7)*2*MaxDecimalExponent-MaxDecimalExponent))
			data = data[1:]
		case 2:
			// The same value at another scale.
			c := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(v%4)), nil)
			c.Mul(c, big.NewInt(int64(int8(v))>>2))
			ds = append(ds, decimal.NewFromBigInt(c, exp-int32(v%4)))
		default:
			ds = append(ds, decimal.New(int64(int8(v))%4, exp))
		}
	}
	return ds
}

// The v30 aggregators' sorts must leave values in the order sort.Slice with
// decimal.Cmp leaves them, which is what nodes of the previous version sort
// by. Otherwise a node could pick a different median than an older one.
func FuzzSortByDecimalMatchesCmp(f *testing.F) {
	// 1, 0.1, -0.01 and 1.0, the same value at two scales.
	f.Add([]byte{0x03, 1, 0x13, 1, 0x23, 0xff, 0x02, 0x05})
	// A negative zero at scale 1, 0.0, 0, 0.01 and -2.
	f.Add([]byte{0x10, 0, 0x13, 0, 0x03, 0, 0x23, 1, 0x03, 0xfe})
	f.Fuzz(func(t *testing.T, data []byte) {
		ds := fuzzSortDecimals(data)
		want := slices.Clone(ds)
		sort.Slice(want, func(i, j int) bool { return want[i].Cmp(want[j]) < 0 })
		got := slices.Clone(ds)
		sortByDecimal(got, func(d decimal.Decimal) decimal.Decimal { return d })
		requireExactDecimals(t, want, got)

		if len(ds) == 0 {
			return
		}
		m, err := MedianOfDecimals(slices.Clone(ds), 1)
		require.NoError(t, err)
		requireExactDecimals(t, want[len(want)/2:len(want)/2+1], []decimal.Decimal{m.(*Decimal).Decimal()})
	})
}

// The v31 sort must leave values in the order cmpDecimalByExponent gives
// them. Values that tie under it have the same bytes, so the sort algorithm
// cannot change the median, whatever order the contributions arrive in.
func FuzzSortByDecimalV31MatchesCmpByExponent(f *testing.F) {
	// 1, 0.1, -0.01 and 1.0, the same value at two scales.
	f.Add([]byte{0x03, 1, 0x13, 1, 0x23, 0xff, 0x02, 0x05})
	// A negative zero at scale 1, 0.0, 0, 0.01 and -2.
	f.Add([]byte{0x10, 0, 0x13, 0, 0x03, 0, 0x23, 1, 0x03, 0xfe})
	f.Fuzz(func(t *testing.T, data []byte) {
		ds := fuzzSortDecimals(data)
		want := slices.Clone(ds)
		slices.SortStableFunc(want, cmpDecimalByExponent)
		got := slices.Clone(ds)
		sortByDecimalV31(got, func(d decimal.Decimal) decimal.Decimal { return d })
		requireExactDecimals(t, want, got)

		if len(ds) == 0 {
			return
		}
		// The pick does not depend on the order of the contributions.
		reversed := slices.Clone(ds)
		slices.Reverse(reversed)
		for _, in := range [][]decimal.Decimal{slices.Clone(ds), reversed} {
			m, err := MedianOfDecimalsV31(in, 1)
			require.NoError(t, err)
			requireExactDecimals(t, want[len(want)/2:len(want)/2+1], []decimal.Decimal{m.(*Decimal).Decimal()})
		}
	})
}

// requireExactDecimals compares decimals byte for byte, as precursors hold
// them: a negative zero differs from zero.
func requireExactDecimals(t *testing.T, want, got []decimal.Decimal) {
	t.Helper()
	require.Len(t, got, len(want))
	for i := range want {
		w, err := want[i].MarshalBinary()
		require.NoError(t, err)
		g, err := got[i].MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, w, g, "index %d: want %s, got %s", i, want[i], got[i])
	}
}
