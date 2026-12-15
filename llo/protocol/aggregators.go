package protocol

import (
	"cmp"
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
// GetAggregatorFunc in the median and the quote, see MedianAggregatorV31 and
// QuoteAggregatorV31.
func GetAggregatorFuncV31(a llotypes.Aggregator) AggregatorFunc {
	switch a {
	case llotypes.AggregatorMedian:
		return MedianAggregatorV31
	case llotypes.AggregatorQuote:
		return QuoteAggregatorV31
	default:
		return GetAggregatorFunc(a)
	}
}

// MedianAggregator is the v30 median. Among decimals that compare equal but
// differ in scale, such as 1.0 and 1.00, it picks whichever sort.Slice leaves
// at the median rank.
func MedianAggregator(values []StreamValue, minContributions int) (StreamValue, error) {
	return medianAggregator(values, minContributions, true)
}

// MedianAggregatorV31 is the v31 median. It does not count timestamped
// contributions it skips, and it orders decimals that compare equal by
// exponent, so the pick does not depend on the sort algorithm.
func MedianAggregatorV31(values []StreamValue, minContributions int) (StreamValue, error) {
	return medianAggregator(values, minContributions, false)
}

// medianAggregator computes the v30 median when v30 is set and the v31 median
// otherwise.
func medianAggregator(values []StreamValue, minContributions int, v30 bool) (StreamValue, error) {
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
				if v30 {
					timestamps = append(timestamps, 0)
				}
				continue
			}
			svalues = append(svalues, v.StreamValue)
			timestamps = append(timestamps, v.ObservedAtNanoseconds)
		}

		medianValue, err := medianAggregator(svalues, minContributions, v30)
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
		return medianOfDecimals(observations, minContributions, v30)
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

// MedianOfDecimals is the v30 median for contributions that are all decimals
// or quotes. It takes the decimals the median compares, in contribution
// order, with a quote's benchmark in place of the quote. Callers that already
// hold the decimals use it to avoid boxing them. It sorts observations in
// place.
func MedianOfDecimals(observations []decimal.Decimal, minContributions int) (StreamValue, error) {
	return medianOfDecimals(observations, minContributions, true)
}

// MedianOfDecimalsV31 is MedianOfDecimals for the v31 median, which orders
// decimals that compare equal by exponent.
func MedianOfDecimalsV31(observations []decimal.Decimal, minContributions int) (StreamValue, error) {
	return medianOfDecimals(observations, minContributions, false)
}

// medianOfDecimals computes the v30 median when v30 is set and the v31 median
// otherwise.
func medianOfDecimals(observations []decimal.Decimal, minContributions int, v30 bool) (StreamValue, error) {
	if len(observations) == 0 && minContributions <= 0 {
		return nil, fmt.Errorf("cannot take median of empty observations")
	}
	if len(observations) < minContributions {
		// Below the contribution floor the median is not guaranteed to sit
		// inside the honest value range, so refuse to produce one.
		return nil, fmt.Errorf("not enough contributions to calculate median: got %d, need %d", len(observations), minContributions)
	}
	switch {
	case sameExponent(observations):
		// With one exponent, decoded values that compare equal have the
		// same bytes, so tie order can't change the pick, and v31's order is
		// Cmp's.
		slices.SortFunc(observations, func(a, b decimal.Decimal) int { return a.Cmp(b) })
	case !v30:
		sortByDecimalV31(observations, func(d decimal.Decimal) decimal.Decimal { return d })
	default:
		// With mixed exponents 1.0 and 1.00 tie, and the v30 pick rests on
		// the tie order of sort.Slice, which every node must share.
		sortByDecimal(observations, func(d decimal.Decimal) decimal.Decimal { return d })
	}
	// We use a "rank-k" median here, instead one could average in case of
	// an even number of observations.
	// In the case of an even number, the higher value is chosen.
	// e.g. [1, 2, 3, 4] -> 3
	return ToDecimal(observations[len(observations)/2]), nil
}

// cmpDecimalByExponent compares a and b by value, then by exponent. Decimals
// that tie under it have the same bytes, so any sort algorithm picks the same
// median. That holds for a negative zero too, which the gob decoding keeps.
// Zeros order by exponent, then a negative zero before an unsigned one,
// because rescaling drops the sign of zero and big.Int.Cmp orders -0 below 0.
// Test_cmpDecimalByExponent_NegativeZero pins that order.
func cmpDecimalByExponent(a, b decimal.Decimal) int {
	if c := a.Cmp(b); c != 0 {
		return c
	}
	return cmp.Compare(a.Exponent(), b.Exponent())
}

func sameExponent(ds []decimal.Decimal) bool {
	if len(ds) < 2 {
		return true
	}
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
	// type and the values that are not nil in order, which needs no bucket map.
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

// soleType reports the type of the values that are not nil and how many there
// are, if there is at least one and they all share it.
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

// QuoteAggregator is the v30 quote. Each field takes the decimal that
// sort.Slice leaves at the median rank, so among values that compare equal
// but differ in scale the pick depends on the sort before it.
func QuoteAggregator(values []StreamValue, minContributions int) (StreamValue, error) {
	return quoteAggregator(values, minContributions, true)
}

// QuoteAggregatorV31 is the v31 quote. It orders decimals that compare equal by
// exponent, so the pick for each field depends on neither the sort algorithm
// nor the sort before it.
func QuoteAggregatorV31(values []StreamValue, minContributions int) (StreamValue, error) {
	return quoteAggregator(values, minContributions, false)
}

// quoteAggregator computes the v30 quote when v30 is set and the v31 quote
// otherwise.
func quoteAggregator(values []StreamValue, minContributions int, v30 bool) (StreamValue, error) {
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
	if len(observations) == 0 || len(observations) < minContributions {
		// Below the contribution floor the rank medians below are not
		// guaranteed to sit inside the honest value range.
		return nil, fmt.Errorf("not enough valid contributions to aggregate quote: got %d, need %d", len(observations), minContributions)
	}
	// Calculate "rank-k" median for benchmark, bid and ask separately.
	// This is guaranteed not to return values that violate bid<=mid<=ask due
	// to the filter of observations above.
	q := Quote{}
	if !v30 {
		q.Benchmark = rankMedian(observations, func(q *Quote) decimal.Decimal { return q.Benchmark })
		q.Bid = rankMedian(observations, func(q *Quote) decimal.Decimal { return q.Bid })
		q.Ask = rankMedian(observations, func(q *Quote) decimal.Decimal { return q.Ask })
		return &q, nil
	}
	sortByDecimal(observations, func(q *Quote) decimal.Decimal { return q.Benchmark })
	q.Benchmark = observations[len(observations)/2].Benchmark
	sortByDecimal(observations, func(q *Quote) decimal.Decimal { return q.Bid })
	q.Bid = observations[len(observations)/2].Bid
	sortByDecimal(observations, func(q *Quote) decimal.Decimal { return q.Ask })
	q.Ask = observations[len(observations)/2].Ask
	return &q, nil
}

// sortByDecimal sorts xs ascending by key, in exactly the order that
// sort.Slice with decimal.Cmp would leave them. Every pair compares the same
// way as with Cmp. sort.Slice's moves depend only on the outcomes of the
// comparisons, so they are the same too. A rank median among equal values of different scale depends
// on that order, so it must not change. Cmp rescales both sides on every
// comparison by raising ten to their exponent gap. A faulty oracle can make
// that gap as large as 2*MaxDecimalExponent. Here each value is rescaled only
// once, to the smallest exponent.
func sortByDecimal[T any](xs []T, key func(T) decimal.Decimal) {
	if len(xs) < 2 {
		return
	}
	first := key(xs[0]).Exponent()
	minExp := first
	uniform := true
	for _, x := range xs[1:] {
		e := key(x).Exponent()
		minExp = min(minExp, e)
		uniform = uniform && e == first
	}
	if uniform {
		// Quotes often have a common scale. Cmp needs no coefficient copies here.
		sort.Slice(xs, func(i, j int) bool { return key(xs[i]).Cmp(key(xs[j])) < 0 })
		return
	}
	s := scaledSort[T]{xs: xs, c: make([]*big.Int, len(xs))}
	for i, x := range xs {
		d := key(x)
		c := d.Coefficient() // a copy
		if gap := int64(d.Exponent()) - int64(minExp); gap > 2*MaxDecimalExponent || isNegativeZero(c) {
			// Fall back to sort.Slice for a gap wider than decode admits,
			// which no table is worth building for. Also fall back for a
			// negative zero, which a hand-made proto value can carry. Cmp
			// keeps the sign against a zero of the same or a larger exponent
			// but loses it when the negative zero itself is rescaled. A
			// negative zero can then be less than one zero and equal to
			// another. No single rescaling reproduces that.
			sort.Slice(xs, func(i, j int) bool { return key(xs[i]).Cmp(key(xs[j])) < 0 })
			return
		} else if gap > 0 {
			c.Mul(c, powerOfTen(gap))
		}
		s.c[i] = c
	}
	// sort.Sort runs the same pdqsort as sort.Slice, comparison for
	// comparison, without moving elements through reflection.
	sort.Sort(s)
}

// isNegativeZero reports whether c is a zero with the sign bit set, which
// big.Int's gob decoding produces and no arithmetic does.
func isNegativeZero(c *big.Int) bool {
	var zero big.Int
	return c.Sign() == 0 && c.Cmp(&zero) != 0
}

// sortByDecimalV31 sorts xs ascending by key under cmpDecimalByExponent.
// Values that tie under it have the same bytes, so the sort algorithm cannot
// change a rank median. Like sortByDecimal it rescales each value only once,
// to the smallest exponent, and then compares coefficients and exponents.
func sortByDecimalV31[T any](xs []T, key func(T) decimal.Decimal) {
	if len(xs) < 2 {
		return
	}
	byExponent := func(a, b T) int { return cmpDecimalByExponent(key(a), key(b)) }
	first := key(xs[0]).Exponent()
	minExp := first
	uniform := true
	for _, x := range xs[1:] {
		e := key(x).Exponent()
		minExp = min(minExp, e)
		uniform = uniform && e == first
	}
	if uniform {
		// With one exponent cmpDecimalByExponent is Cmp.
		slices.SortFunc(xs, func(a, b T) int { return key(a).Cmp(key(b)) })
		return
	}
	s := scaledSort[T]{xs: xs, c: make([]*big.Int, len(xs)), e: make([]int32, len(xs))}
	for i, x := range xs {
		d := key(x)
		c := d.Coefficient() // a copy
		if gap := int64(d.Exponent()) - int64(minExp); gap > 2*MaxDecimalExponent || isNegativeZero(c) {
			// The same fallbacks as sortByDecimal. A rescaled negative zero
			// loses its sign, which cmpDecimalByExponent orders by.
			slices.SortFunc(xs, byExponent)
			return
		} else if gap > 0 {
			c.Mul(c, powerOfTen(gap))
		}
		s.c[i] = c
		s.e[i] = d.Exponent()
	}
	sort.Sort(s)
}

// scaledSort sorts xs by the rescaled coefficients in c, moving both. If e
// holds the exponents, it breaks ties by exponent, as cmpDecimalByExponent
// does.
type scaledSort[T any] struct {
	xs []T
	c  []*big.Int
	e  []int32
}

func (s scaledSort[T]) Len() int { return len(s.xs) }
func (s scaledSort[T]) Less(i, j int) bool {
	if c := s.c[i].Cmp(s.c[j]); c != 0 || s.e == nil {
		return c < 0
	}
	return s.e[i] < s.e[j]
}
func (s scaledSort[T]) Swap(i, j int) {
	s.xs[i], s.xs[j] = s.xs[j], s.xs[i]
	s.c[i], s.c[j] = s.c[j], s.c[i]
	if s.e != nil {
		s.e[i], s.e[j] = s.e[j], s.e[i]
	}
}

// rankMedian returns the "rank-k" median of field over quotes, ordered by
// cmpDecimalByExponent. It sorts quotes in place.
func rankMedian(quotes []*Quote, field func(*Quote) decimal.Decimal) decimal.Decimal {
	sortByDecimalV31(quotes, field)
	return field(quotes[len(quotes)/2])
}
