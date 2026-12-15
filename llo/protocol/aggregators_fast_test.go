package protocol

import (
	"math/rand"
	"sort"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// referenceMostCommonType and referenceMedian are the aggregators before their
// fast paths. The fast paths must pick exactly the same values, because nodes
// that disagree on a median fork the round.
func referenceMostCommonType(values []StreamValue) (LLOStreamValue_Type, []StreamValue) {
	buckets := make(map[LLOStreamValue_Type][]StreamValue)
	var mostCommonType LLOStreamValue_Type
	var largestBucket []StreamValue
	for _, value := range values {
		if value != nil {
			bucketType := value.Type()
			buckets[bucketType] = append(buckets[bucketType], value)
			if len(buckets[bucketType]) > len(largestBucket) || (len(buckets[bucketType]) == len(largestBucket) && bucketType < mostCommonType) {
				largestBucket = buckets[bucketType]
				mostCommonType = bucketType
			}
		}
	}
	return mostCommonType, largestBucket
}

func referenceMedian(values []StreamValue) decimal.Decimal {
	observations := make([]decimal.Decimal, 0, len(values))
	for _, value := range values {
		switch v := value.(type) {
		case *Decimal:
			observations = append(observations, v.Decimal())
		case *Quote:
			observations = append(observations, v.Benchmark)
		}
	}
	sort.Slice(observations, func(i, j int) bool { return observations[i].Cmp(observations[j]) < 0 })
	return observations[len(observations)/2]
}

// randomContributions draws n contributions from a small value range, so
// ties are common. With mixedScale some values are written with an extra
// trailing zero, which ties numerically but not in bytes.
func randomContributions(r *rand.Rand, n int, mixedScale, mixedTypes bool) []StreamValue {
	values := make([]StreamValue, n)
	for i := range values {
		d := decimal.New(int64(r.Intn(7)-3), -2)
		if mixedScale && r.Intn(3) == 0 {
			d = decimal.New(d.CoefficientInt64()*10, -3)
		}
		switch {
		case mixedTypes && r.Intn(5) == 0:
			values[i] = nil
		case mixedTypes && r.Intn(5) == 0:
			values[i] = &Quote{Bid: d, Benchmark: d, Ask: d}
		default:
			values[i] = ToDecimal(d)
		}
	}
	return values
}

func Test_AggregatorFastPathsMatchReference(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for i := range 20_000 {
		n := 1 + r.Intn(31)
		values := randomContributions(r, n, i%2 == 0, i%3 == 0)

		typ, bucket := mostCommonType(values)
		wantTyp, wantBucket := referenceMostCommonType(values)
		require.Equal(t, wantTyp, typ)
		require.Equal(t, wantBucket, bucket)

		if wantTyp != LLOStreamValue_Decimal && wantTyp != LLOStreamValue_Quote {
			continue
		}
		got, err := MedianAggregatorV31(values, 1)
		if len(wantBucket) == 0 {
			continue
		}
		require.NoError(t, err)
		want := referenceMedian(values)
		gotD := got.(*Decimal).Decimal()
		require.Equal(t, want.Exponent(), gotD.Exponent(), "values %v", values)
		require.Equal(t, 0, want.Coefficient().Cmp(gotD.Coefficient()), "values %v", values)
	}
}

func BenchmarkMedianAggregatorV31(b *testing.B) {
	r := rand.New(rand.NewSource(1))
	values := make([]StreamValue, 31)
	for i := range values {
		values[i] = ToDecimal(decimal.New(345612345678+r.Int63n(1000), -8))
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := MedianAggregatorV31(values, 11); err != nil {
			b.Fatal(err)
		}
	}
}
