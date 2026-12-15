package protocol

import (
	"math/rand"
	"slices"
	"sort"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// referenceMostCommonType is mostCommonType before its fast path. The
// aggregators must pick exactly the same values as the references below,
// because nodes that disagree on a median fork the round.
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

// referenceMedian is the median before its fast path for v30, and an
// independent rank median by value then exponent for v31. It returns the
// median decimal and, for timestamped contributions, the median timestamp.
func referenceMedian(typ LLOStreamValue_Type, values []StreamValue, v30 bool) (decimal.Decimal, uint64) {
	var observations []decimal.Decimal
	var timestamps []uint64
	for _, value := range values {
		switch v := value.(type) {
		case *Decimal:
			if typ != LLOStreamValue_TimestampedStreamValue {
				observations = append(observations, v.Decimal())
			}
		case *Quote:
			if typ != LLOStreamValue_TimestampedStreamValue {
				observations = append(observations, v.Benchmark)
			}
		case *TimestampedStreamValue:
			if typ == LLOStreamValue_TimestampedStreamValue {
				observations = append(observations, v.StreamValue.(*Decimal).Decimal())
				timestamps = append(timestamps, v.ObservedAtNanoseconds)
			}
		}
	}
	var ts uint64
	if len(timestamps) > 0 {
		slices.Sort(timestamps)
		ts = timestamps[len(timestamps)/2]
	}
	return referenceRank(observations, v30), ts
}

// referenceRank returns the "rank-k" median of ds. v30 orders ties with
// sort.Slice. v31 orders them by exponent.
func referenceRank(ds []decimal.Decimal, v30 bool) decimal.Decimal {
	ds = slices.Clone(ds)
	if v30 {
		sort.Slice(ds, func(i, j int) bool { return ds[i].Cmp(ds[j]) < 0 })
	} else {
		sort.SliceStable(ds, func(i, j int) bool {
			if c := ds[i].Cmp(ds[j]); c != 0 {
				return c < 0
			}
			return ds[i].Exponent() < ds[j].Exponent()
		})
	}
	return ds[len(ds)/2]
}

// referenceQuote is the quote before v31. v30 sorts one slice three times in
// a row. v31 ranks each field on its own.
func referenceQuote(values []StreamValue, v30 bool) *Quote {
	var observations []*Quote
	for _, value := range values {
		if v, ok := value.(*Quote); ok && v.IsValid() {
			observations = append(observations, v)
		}
	}
	if !v30 {
		var bids, benchmarks, asks []decimal.Decimal
		for _, o := range observations {
			bids = append(bids, o.Bid)
			benchmarks = append(benchmarks, o.Benchmark)
			asks = append(asks, o.Ask)
		}
		return &Quote{Bid: referenceRank(bids, false), Benchmark: referenceRank(benchmarks, false), Ask: referenceRank(asks, false)}
	}
	q := &Quote{}
	sort.Slice(observations, func(i, j int) bool { return observations[i].Benchmark.Cmp(observations[j].Benchmark) < 0 })
	q.Benchmark = observations[len(observations)/2].Benchmark
	sort.Slice(observations, func(i, j int) bool { return observations[i].Bid.Cmp(observations[j].Bid) < 0 })
	q.Bid = observations[len(observations)/2].Bid
	sort.Slice(observations, func(i, j int) bool { return observations[i].Ask.Cmp(observations[j].Ask) < 0 })
	q.Ask = observations[len(observations)/2].Ask
	return q
}

// randomContributions draws n contributions from a small value range, so
// ties are common. With mixedScale some values are written with an extra
// trailing zero, which ties numerically but not in bytes. With timestamped
// every value that is not nil is wrapped in a TimestampedStreamValue.
func randomContributions(r *rand.Rand, n int, mixedScale, mixedTypes, timestamped bool) []StreamValue {
	values := make([]StreamValue, n)
	for i := range values {
		d := decimal.New(int64(r.Intn(7)-3), -2)
		if mixedScale && r.Intn(3) == 0 {
			d = decimal.New(d.CoefficientInt64()*10, -3)
		}
		spread := decimal.New(int64(r.Intn(3)), -2)
		switch {
		case mixedTypes && r.Intn(5) == 0:
			values[i] = nil
		case mixedTypes && r.Intn(5) == 0:
			values[i] = &Quote{Bid: d.Sub(spread), Benchmark: d, Ask: d.Add(spread)}
		case mixedTypes && r.Intn(5) == 0:
			values[i] = &TimestampedStreamValue{ObservedAtNanoseconds: uint64(r.Intn(5)), StreamValue: ToDecimal(d)}
		default:
			values[i] = ToDecimal(d)
		}
		if timestamped && values[i] != nil {
			if _, ok := values[i].(*TimestampedStreamValue); !ok {
				values[i] = &TimestampedStreamValue{ObservedAtNanoseconds: uint64(r.Intn(5)), StreamValue: ToDecimal(d)}
			}
		}
	}
	return values
}

func requireSameBytes(t *testing.T, want, got StreamValue, msgAndArgs ...any) {
	t.Helper()
	wantB, err := want.MarshalBinary()
	require.NoError(t, err)
	gotB, err := got.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, wantB, gotB, msgAndArgs...)
}

func Test_AggregatorFastPathsMatchReference(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for i := range 20_000 {
		n := 1 + r.Intn(31)
		values := randomContributions(r, n, i%2 == 0, i%3 == 0, i%5 == 0)

		typ, bucket := mostCommonType(values)
		wantTyp, wantBucket := referenceMostCommonType(values)
		require.Equal(t, wantTyp, typ)
		require.Equal(t, wantBucket, bucket)
		if len(wantBucket) == 0 {
			continue
		}

		for _, v30 := range []bool{true, false} {
			median := MedianAggregatorV31
			quote := QuoteAggregatorV31
			if v30 {
				median, quote = MedianAggregator, QuoteAggregator
			}

			got, err := median(values, 1)
			require.NoError(t, err)
			wantD, wantTS := referenceMedian(wantTyp, values, v30)
			if wantTyp == LLOStreamValue_TimestampedStreamValue {
				tsv := got.(*TimestampedStreamValue)
				require.Equal(t, wantTS, tsv.ObservedAtNanoseconds, "v30 %v values %v", v30, values)
				got = tsv.StreamValue
			}
			requireSameBytes(t, ToDecimal(wantD), got, "v30 %v values %v", v30, values)

			if wantTyp == LLOStreamValue_Quote {
				got, err := quote(values, 1)
				require.NoError(t, err)
				requireSameBytes(t, referenceQuote(values, v30), got, "v30 %v values %v", v30, values)
			}
		}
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
