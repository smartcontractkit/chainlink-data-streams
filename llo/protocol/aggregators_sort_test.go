package protocol

import (
	"encoding/binary"
	"math/big"
	"math/rand/v2"
	"slices"
	"sort"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func randomSortDecimal(rng *rand.Rand) decimal.Decimal {
	switch rng.IntN(4) {
	case 0: // 1 at another scale: ties that Cmp can't break
		e := int32(rng.IntN(5))
		return decimal.NewFromBigInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(e)), nil), -e)
	case 1:
		return decimal.New(rng.Int64N(1000)-500, int32(rng.IntN(2*MaxDecimalExponent+1)-MaxDecimalExponent))
	default:
		c := new(big.Int).Lsh(big.NewInt(1), uint(rng.IntN(MaxDecimalCoefficientBits)))
		c.Add(c, big.NewInt(rng.Int64()))
		if rng.IntN(2) == 0 {
			c.Neg(c)
		}
		return decimal.NewFromBigInt(c, int32(rng.IntN(2*MaxDecimalExponent+1)-MaxDecimalExponent))
	}
}

func requireSameDecimals(t *testing.T, want, got []decimal.Decimal) {
	t.Helper()
	for i := range want {
		require.Equal(t, want[i].Exponent(), got[i].Exponent(), i)
		require.Zero(t, want[i].Coefficient().Cmp(got[i].Coefficient()), i)
	}
}

// negativeZeroDecimal is a zero with the sign bit set, as big.Int's gob
// decoding produces from a peer's bytes.
func negativeZeroDecimal(exp int32) decimal.Decimal {
	b := binary.BigEndian.AppendUint32(nil, uint32(exp)) //nolint:gosec // G115 two's complement, as decimal writes it
	b = append(b, 1<<1|1)
	var d decimal.Decimal
	if err := d.UnmarshalBinary(b); err != nil {
		panic(err)
	}
	return d
}

// The quote aggregator sorts one slice three times, and each sort starts from
// the order the previous one left. The picks match only if every sort does.
func TestQuoteAggregatorMatchesCmpSorts(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for range 1000 {
		var values []StreamValue
		var valid []*Quote
		for range 4 + rng.IntN(28) {
			mid := randomSortDecimal(rng)
			q := &Quote{Bid: mid.Sub(decimal.New(rng.Int64N(3), mid.Exponent())), Benchmark: mid, Ask: mid.Add(decimal.New(rng.Int64N(3), mid.Exponent()))}
			values = append(values, q)
			valid = append(valid, q)
		}
		want := Quote{}
		obs := slices.Clone(valid)
		sort.Slice(obs, func(i, j int) bool { return obs[i].Benchmark.Cmp(obs[j].Benchmark) < 0 })
		want.Benchmark = obs[len(obs)/2].Benchmark
		sort.Slice(obs, func(i, j int) bool { return obs[i].Bid.Cmp(obs[j].Bid) < 0 })
		want.Bid = obs[len(obs)/2].Bid
		sort.Slice(obs, func(i, j int) bool { return obs[i].Ask.Cmp(obs[j].Ask) < 0 })
		want.Ask = obs[len(obs)/2].Ask

		got, err := QuoteAggregator(values, 1)
		require.NoError(t, err)
		q := got.(*Quote)
		requireSameDecimals(t, []decimal.Decimal{want.Benchmark, want.Bid, want.Ask}, []decimal.Decimal{q.Benchmark, q.Bid, q.Ask})
	}
}
func BenchmarkQuoteAggregatorScale(b *testing.B) {
	for _, name := range []string{"uniform", "mixed"} {
		b.Run(name, func(b *testing.B) {
			var v []StreamValue
			for i := range 31 {
				x := int64(1000000000 + (i*13)%31)
				e := int32(-8)
				mult := int64(1)
				if name == "mixed" && i%2 == 0 {
					e--
					mult = 10
				}
				v = append(v, &Quote{Benchmark: decimal.New(x*mult, e), Bid: decimal.New((x-1)*mult, e), Ask: decimal.New((x+1)*mult, e)})
			}
			for _, agg := range []struct {
				name string
				f    AggregatorFunc
			}{{"v30", QuoteAggregator}, {"v31", QuoteAggregatorV31}} {
				b.Run(agg.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						if _, err := agg.f(v, 21); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

// BenchmarkMedianOfDecimalsScale compares the v30 and v31 tie orders on 31
// contributions at one scale, at two adjacent scales, and at the exponent
// bounds, where a comparison rescales by ten to the 2,000.
func BenchmarkMedianOfDecimalsScale(b *testing.B) {
	for _, name := range []string{"uniform", "mixed", "wide"} {
		ds := make([]decimal.Decimal, 31)
		for i := range ds {
			x := int64(1000000000 + (i*13)%31)
			switch {
			case name == "mixed" && i%2 == 0:
				ds[i] = decimal.New(x*10, -9)
			case name == "wide" && i%3 == 0:
				ds[i] = decimal.New(x, MaxDecimalExponent)
			case name == "wide" && i%3 == 1:
				ds[i] = decimal.New(x, -MaxDecimalExponent)
			default:
				ds[i] = decimal.New(x, -8)
			}
		}
		for _, median := range []struct {
			name string
			f    func([]decimal.Decimal, int) (StreamValue, error)
		}{{"v30", MedianOfDecimals}, {"v31", MedianOfDecimalsV31}} {
			b.Run(name+"/"+median.name, func(b *testing.B) {
				buf := make([]decimal.Decimal, len(ds))
				b.ReportAllocs()
				for b.Loop() {
					copy(buf, ds)
					if _, err := median.f(buf, 21); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func TestMedianOfDecimalsEmpty(t *testing.T) {
	for _, min := range []int{-1, 0, 1} {
		_, err := MedianOfDecimals(nil, min)
		require.Error(t, err)
	}
}
