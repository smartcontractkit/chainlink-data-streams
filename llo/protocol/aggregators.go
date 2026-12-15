package protocol

import (
	"fmt"
	"math/big"
	"slices"
	"sort"

	"github.com/shopspring/decimal"
	"golang.org/x/exp/maps"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

// AggregatorFunc aggregates contributions, requiring at least
// minContributions usable values of the selected type.
type AggregatorFunc func(contributions []StreamValue, minContributions int) (StreamValue, error)

// GetAggregatorFunc returns the v30 aggregator for a.
func GetAggregatorFunc(a llotypes.Aggregator) AggregatorFunc {
	switch a {
	case llotypes.AggregatorMedian:
		return MedianAggregator
	case llotypes.AggregatorMode:
		return ModeAggregator
	case llotypes.AggregatorQuote:
		return QuoteAggregator
	default:
		return nil
	}
}

// GetAggregatorFuncV31 returns the v31 aggregator for a. It differs from
// GetAggregatorFunc only in the median, see MedianAggregatorV31.
func GetAggregatorFuncV31(a llotypes.Aggregator) AggregatorFunc {
	if a == llotypes.AggregatorMedian {
		return MedianAggregatorV31
	}
	return GetAggregatorFunc(a)
}

// MedianAggregator is the v30 median.
func MedianAggregator(values []StreamValue, minContributions int) (StreamValue, error) {
	return medianAggregator(values, minContributions, true)
}

// MedianAggregatorV31 is the v31 median
func MedianAggregatorV31(values []StreamValue, minContributions int) (StreamValue, error) {
	return medianAggregator(values, minContributions, false)
}

func medianAggregator(values []StreamValue, minContributions int, countSkippedTimestamps bool) (StreamValue, error) {
	typ, typValues := mostCommonType(values)

	switch typ {
	case LLOStreamValue_TimestampedStreamValue:
		svalues := make([]StreamValue, 0, len(typValues))
		timestamps := make([]uint64, 0, len(typValues))
		for _, value := range typValues {
			v, is := value.(*TimestampedStreamValue)
			if !is {
				return nil, fmt.Errorf("invariant violation, expected TimestampedStreamValue, got %T", value)
			}
			if v == nil || v.StreamValue == nil || v.StreamValue.Type() != LLOStreamValue_Decimal {
				// Only decimal is allowed for now, for simplicity.
				//
				// NOTE: This could get into an infinite loop if a malicious node sends
				// a TimestampedStreamValue with nested TimestampedStreamValues inside
				// it, so you definitely want to discard those.
				if countSkippedTimestamps {
					timestamps = append(timestamps, 0)
				}
				continue
			}
			svalues = append(svalues, v.StreamValue)
			timestamps = append(timestamps, v.ObservedAtNanoseconds)
		}

		medianValue, err := medianAggregator(svalues, minContributions, countSkippedTimestamps)
		if err != nil {
			return nil, err
		}
		sort.Slice(timestamps, func(i, j int) bool { return timestamps[i] < timestamps[j] })
		return &TimestampedStreamValue{
			ObservedAtNanoseconds: (timestamps[len(timestamps)/2]),
			StreamValue:           medianValue,
		}, nil
	case LLOStreamValue_Decimal, LLOStreamValue_Quote:
		observations := make([]decimal.Decimal, 0, len(values))
		for _, value := range values {
			switch v := value.(type) {
			case *Decimal:
				observations = append(observations, v.Decimal())
			case *Quote:
				observations = append(observations, v.Benchmark)
			default:
				// Unexpected type, skip
				continue
			}
		}
		if len(observations) < minContributions {
			// Below the contribution floor the median is not guaranteed to sit
			// inside the honest value range, so refuse to produce one.
			return nil, fmt.Errorf("not enough contributions to calculate median: got %d, need %d", len(observations), minContributions)
		}
		if sameExponent(observations) {
			// With one exponent, equal values are identical, so tie order
			// can't change the pick. With mixed exponents 1.0 and 1.00 tie,
			// and the pick rests on sort.Slice's tie order, which every node
			// must share. slices.SortFunc breaks ties the same way today, but
			// nothing promises that.
			slices.SortFunc(observations, func(a, b decimal.Decimal) int { return a.Cmp(b) })
		} else {
			sort.Slice(observations, func(i, j int) bool { return observations[i].Cmp(observations[j]) < 0 })
		}
		// We use a "rank-k" median here, instead one could average in case of
		// an even number of observations.
		// In the case of an even number, the higher value is chosen.
		// e.g. [1, 2, 3, 4] -> 3
		return ToDecimal(observations[len(observations)/2]), nil
	default:
		return nil, fmt.Errorf("cannot take median of unsupported StreamValue type %v", typ)
	}
}

// ModeAggregator works on arbitrary StreamValue types
// It picks the most common value
// There must be at least minContributions contributions in agreement in order
// to produce a value
// nil contributions are ignored
//
// Values are compared in canonical form (see canonicalModeValue), so decimals
// that differ only in scale agree. A TimestampedStreamValue votes on its inner
// value alone, and the result carries the median timestamp of the
// contributions that agreed on it.
func ModeAggregator(values []StreamValue, minContributions int) (StreamValue, error) {
	largestBucketType, largestBucket := mostCommonType(values)

	// find the most common value in the bucket
	// use serialized canonical representation for comparison/equality
	counts := make(map[string]int)
	timestamps := make(map[string][]uint64)
	for _, value := range largestBucket {
		canonical, observedAt, err := canonicalModeValue(value)
		if err != nil {
			return nil, err
		}
		b, err := canonical.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("failed to marshal value: %w", err)
		}
		counts[string(b)]++
		if largestBucketType == LLOStreamValue_TimestampedStreamValue {
			timestamps[string(b)] = append(timestamps[string(b)], observedAt)
		}
	}
	var modeSerialized []byte
	var modeCount int
	// tie-break selecting lowest "key"
	keys := maps.Keys(counts)
	slices.Sort(keys)
	for _, value := range keys {
		count := counts[value]
		if count > modeCount {
			modeSerialized = []byte(value)
			modeCount = count
		}
	}

	if modeCount < minContributions {
		return nil, fmt.Errorf("not enough contributions in agreement to calculate mode: most common value had %d, need %d", modeCount, minContributions)
	}
	if len(modeSerialized) == 0 {
		return nil, nil
	}
	val, err := UnmarshalProtoStreamValue(&LLOStreamValue{Type: largestBucketType, Value: modeSerialized})
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal value: %w", err)
	}
	if tsv, ok := val.(*TimestampedStreamValue); ok {
		ts := timestamps[string(modeSerialized)]
		slices.Sort(ts)
		tsv.ObservedAtNanoseconds = ts[len(ts)/2]
	}
	return val, nil
}

// canonicalModeValue returns the form of v that ModeAggregator votes on.
// A TimestampedStreamValue has its timestamp cleared and returned separately,
// since honest oracles rarely observe at the same nanosecond.
func canonicalModeValue(v StreamValue) (StreamValue, uint64, error) {
	tsv, ok := v.(*TimestampedStreamValue)
	if !ok {
		return canonicalStreamValue(v), 0, nil
	}
	if tsv == nil || tsv.StreamValue == nil {
		return nil, 0, ErrNilStreamValue
	}
	return &TimestampedStreamValue{StreamValue: canonicalStreamValue(tsv.StreamValue)}, tsv.ObservedAtNanoseconds, nil
}

// canonicalStreamValue rewrites the decimals in v to canonical form, so equal
// values serialize to equal bytes. Other types are returned unchanged.
func canonicalStreamValue(v StreamValue) StreamValue {
	switch v := v.(type) {
	case *Decimal:
		if v == nil {
			return v
		}
		return ToDecimal(canonicalDecimal(v.Decimal()))
	case *Quote:
		if v == nil {
			return v
		}
		return &Quote{
			Bid:       canonicalDecimal(v.Bid),
			Benchmark: canonicalDecimal(v.Benchmark),
			Ask:       canonicalDecimal(v.Ask),
		}
	default:
		return v
	}
}

// CanonicalDecimal returns the canonical form of d. See canonicalDecimal.
func CanonicalDecimal(d decimal.Decimal) decimal.Decimal {
	return canonicalDecimal(d)
}

// canonicalDecimal strips trailing zeros from the coefficient of d, so 1.0
// and 1.00 both become 1. Zero becomes 0e0. Stripping stops at
// MaxDecimalExponent so the result still decodes. The form stays unique, as
// it is the smallest coefficient for that value with an exponent in bounds.
func canonicalDecimal(d decimal.Decimal) decimal.Decimal {
	coef := d.Coefficient()
	if coef.Sign() == 0 {
		return decimal.New(0, 0)
	}
	exp := d.Exponent()
	ten := big.NewInt(10)
	quo, rem := new(big.Int), new(big.Int)
	for exp < MaxDecimalExponent {
		quo.QuoRem(coef, ten, rem)
		if rem.Sign() != 0 {
			break
		}
		coef, quo = quo, coef
		exp++
	}
	return decimal.NewFromBigInt(coef, exp)
}

func sameExponent(ds []decimal.Decimal) bool {
	for _, d := range ds[1:] {
		if d.Exponent() != ds[0].Exponent() {
			return false
		}
	}
	return true
}

// The returned bucket may alias values. Callers must treat it as read-only.
func mostCommonType(values []StreamValue) (LLOStreamValue_Type, []StreamValue) {
	// Contributions nearly always share one type. The result is then that
	// type and the non-nil values in order, which needs no bucket map.
	if typ, n, ok := soleType(values); ok {
		if n == len(values) {
			return typ, values
		}
		bucket := make([]StreamValue, 0, n)
		for _, value := range values {
			if value != nil {
				bucket = append(bucket, value)
			}
		}
		return typ, bucket
	}

	// Initialize variables to track the most common type
	buckets := make(map[LLOStreamValue_Type][]StreamValue)
	var mostCommonType LLOStreamValue_Type
	var largestBucket []StreamValue

	// Remove nils, bucket by type, and find the most common type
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

// soleType reports the type of the non-nil values and how many there are, if
// there is at least one and they all share it.
func soleType(values []StreamValue) (typ LLOStreamValue_Type, n int, ok bool) {
	for _, value := range values {
		if value == nil {
			continue
		}
		t := value.Type()
		if n > 0 && t != typ {
			return 0, 0, false
		}
		typ = t
		n++
	}
	return typ, n, n > 0
}

func QuoteAggregator(values []StreamValue, minContributions int) (StreamValue, error) {
	var observations []*Quote
	for _, value := range values {
		if v, ok := value.(*Quote); !ok {
			// Unexpected type, skip
			continue
		} else if v.IsValid() {
			observations = append(observations, v)
		}
		// Exclude Quotes that violate bid<=mid<=ask
	}
	if len(observations) < minContributions {
		// Below the contribution floor the rank medians below are not
		// guaranteed to sit inside the honest value range.
		return nil, fmt.Errorf("not enough valid contributions to aggregate quote: got %d, need %d", len(observations), minContributions)
	}
	// Calculate "rank-k" median for benchmark, bid and ask separately.
	// This is guaranteed not to return values that violate bid<=mid<=ask due
	// to the filter of observations above.
	q := Quote{}
	sort.Slice(observations, func(i, j int) bool { return observations[i].Benchmark.Cmp(observations[j].Benchmark) < 0 })
	q.Benchmark = observations[len(observations)/2].Benchmark
	sort.Slice(observations, func(i, j int) bool { return observations[i].Bid.Cmp(observations[j].Bid) < 0 })
	q.Bid = observations[len(observations)/2].Bid
	sort.Slice(observations, func(i, j int) bool { return observations[i].Ask.Cmp(observations[j].Ask) < 0 })
	q.Ask = observations[len(observations)/2].Ask
	return &q, nil
}
