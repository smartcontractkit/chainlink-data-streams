package llo

import (
	"cmp"
	"maps"
	"math"
	"math/big"
	"math/bits"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// decimalColumns holds a blob's values in typed form. Plain decimals whose
// coefficient fits an int64, the common case, are stored as three columns of
// ascending stream IDs, coefficients and exponents. Every other value is in
// rest, keyed by stream. No stream is in both. Every reader of the memoized
// blob shares the columns, so nothing modifies them after decode.
type decimalColumns struct {
	ids  []llotypes.StreamID
	coef []int64
	exp  []int32
	rest protocol.StreamValues
}

// value returns the i-th value as the decimal the map decode would have built.
func (c *decimalColumns) value(i int) *protocol.Decimal {
	return protocol.ToDecimal(decimal.New(c.coef[i], c.exp[i]))
}

func (c *decimalColumns) len() int { return len(c.ids) + len(c.rest) }

// has reports whether c holds a value for id.
func (c *decimalColumns) has(id llotypes.StreamID) bool {
	if _, ok := slices.BinarySearch(c.ids, id); ok {
		return true
	}
	_, ok := c.rest[id]
	return ok
}

// streamValues builds the map the columns stand in for.
func (c *decimalColumns) streamValues() protocol.StreamValues {
	backing := make([]protocol.Decimal, len(c.ids))
	out := make(protocol.StreamValues, c.len())
	for i, id := range c.ids {
		backing[i] = protocol.Decimal(decimal.New(c.coef[i], c.exp[i]))
		out[id] = &backing[i]
	}
	maps.Copy(out, c.rest)
	return out
}

// columnsOf returns values in typed form, as decodeColumnarBlobPayloadAs
// would hold them.
func columnsOf(values protocol.StreamValues) *decimalColumns {
	c := &decimalColumns{ids: make([]llotypes.StreamID, 0, len(values))}
	for id := range values {
		c.ids = append(c.ids, id)
	}
	slices.Sort(c.ids)
	c.coef = make([]int64, 0, len(values))
	c.exp = make([]int32, 0, len(values))
	ids := c.ids
	c.ids = c.ids[:0]
	for _, id := range ids {
		v := values[id]
		if d, ok := v.(*protocol.Decimal); ok && d != nil {
			if coef, fits := int64Coefficient(d.Decimal()); fits {
				c.ids = append(c.ids, id)
				c.coef = append(c.coef, coef)
				c.exp = append(c.exp, d.Decimal().Exponent())
				continue
			}
		}
		if c.rest == nil {
			c.rest = protocol.StreamValues{}
		}
		c.rest[id] = v
	}
	return c
}

// int64Coefficient returns d's coefficient if an int64 holds it exactly. A
// negative zero does not count as fitting. No arithmetic produces one.
// big.Int's gob decoding keeps the sign of a zero magnitude, though, so a
// hand-made proto blob can carry one. The generic median sorts a negative zero below
// zero and returns it with its sign. Every node must reach that same result.
func int64Coefficient(d decimal.Decimal) (int64, bool) {
	c := d.Coefficient()
	var zero big.Int
	if !c.IsInt64() || (c.Sign() == 0 && c.Cmp(&zero) != 0) {
		return 0, false
	}
	return c.Int64(), true
}

// overlayColumns returns a's values overlaid with b's, as copying b's map
// onto a's with maps.Copy would. A stream that b holds replaces a's value
// even if b's value is nil. Neither input is modified, because memoized
// columns are shared.
func overlayColumns(a, b *decimalColumns) *decimalColumns {
	out := &decimalColumns{
		ids:  make([]llotypes.StreamID, 0, max(len(a.ids), len(b.ids))),
		coef: make([]int64, 0, max(len(a.ids), len(b.ids))),
		exp:  make([]int32, 0, max(len(a.ids), len(b.ids))),
	}
	take := func(c *decimalColumns, i int) {
		out.ids = append(out.ids, c.ids[i])
		out.coef = append(out.coef, c.coef[i])
		out.exp = append(out.exp, c.exp[i])
	}
	i, j := 0, 0
	for i < len(a.ids) || j < len(b.ids) {
		switch {
		case j == len(b.ids) || (i < len(a.ids) && a.ids[i] < b.ids[j]):
			// b may hold the stream outside its columns.
			if _, over := b.rest[a.ids[i]]; !over {
				take(a, i)
			}
			i++
		case i == len(a.ids) || b.ids[j] < a.ids[i]:
			take(b, j)
			j++
		default:
			take(b, j)
			i++
			j++
		}
	}
	if len(a.rest)+len(b.rest) > 0 {
		out.rest = make(protocol.StreamValues, len(a.rest)+len(b.rest))
		for id, v := range a.rest {
			if !b.has(id) {
				out.rest[id] = v
			}
		}
		maps.Copy(out.rest, b.rest)
	}
	return out
}

func (o Observation) streamValues() protocol.StreamValues {
	if o.columns != nil {
		return o.columns.streamValues()
	}
	return o.StreamValues
}

func (o Observation) streamCount() int {
	if o.columns != nil {
		return o.columns.len()
	}
	return len(o.StreamValues)
}

// valuesRef is one observation's stream values with the times freshness
// judges them by, in either form.
type valuesRef struct {
	values                 protocol.StreamValues
	cols                   *decimalColumns
	cycleStartSeqNr        uint64
	observedTimestampNanos uint64
}

// columnTally is the per-stream tally without copying values. It holds the
// union of the observations' stream IDs, ascending, and for each ID a mask of
// the observations that carry it. A stream's contributions are those
// observations' values in observation order, as in the per-stream tally.
type columnTally struct {
	ids  []llotypes.StreamID
	refs []valuesRef
	// cols[i] is refs[i].cols.
	cols []*decimalColumns
	// pos[i] maps a stream's index in ids to its index in refs[i]'s columns,
	// or -1 if they don't hold it. It is nil when refs[i]'s column IDs equal
	// ids, the common case, or when refs[i] has no columns.
	pos [][]int32
	// carries[u] has bit i set when refs[i] has a value for ids[u].
	carries []uint64
}

// tallyColumns falls back to the map tally for sparse or map-only input.
func tallyColumns(refs []valuesRef) *columnTally {
	// carries is a uint64 bitmask per stream, which fits MaxOracles (31).
	if len(refs) > 64 {
		return nil
	}
	// A few narrow senders don't justify indexing a mostly boxed round.
	var narrow, boxed int
	for _, r := range refs {
		if r.cols != nil {
			narrow += len(r.cols.ids)
		}
		boxed += len(r.restValues())
	}
	if narrow == 0 || narrow < boxed {
		return nil
	}
	t := &columnTally{refs: refs, cols: make([]*decimalColumns, len(refs)), pos: make([][]int32, len(refs))}
	for i, r := range refs {
		t.cols[i] = r.cols
	}

	// Oracles mostly read the same streams, so compare before merging.
	var others []llotypes.StreamID
	for _, r := range refs {
		if r.cols != nil && !slices.Equal(t.ids, r.cols.ids) {
			if t.ids == nil {
				t.ids = r.cols.ids
			} else {
				t.ids = mergeIDs(t.ids, r.cols.ids)
			}
		}
		for id, v := range r.restValues() {
			if v != nil {
				if _, ok := slices.BinarySearch(t.ids, id); !ok {
					others = append(others, id)
				}
			}
		}
	}
	if len(others) > 0 {
		slices.Sort(others)
		t.ids = mergeIDs(t.ids, slices.Compact(others))
	}

	// Bound the total position slots by the number of contributions. A
	// disjoint union would otherwise need a dense row per observation.
	total := 0
	for _, r := range refs {
		if r.cols == nil {
			total += len(r.values)
			continue
		}
		total += r.cols.len()
	}
	if len(t.ids)*len(refs) > 4*total {
		return nil
	}

	t.carries = make([]uint64, len(t.ids))
	var everywhere uint64
	// Reuse the last partial layout. A single extra ID from one oracle
	// otherwise builds identical position tables for all its peers.
	var lastIDs []llotypes.StreamID
	var lastPos []int32
	for i, r := range refs {
		bit := uint64(1) << i
		if r.cols != nil {
			switch ids := r.cols.ids; {
			case slices.Equal(ids, t.ids):
				everywhere |= bit
			case lastPos != nil && slices.Equal(ids, lastIDs):
				t.pos[i] = lastPos
				for u, j := range lastPos {
					if j >= 0 {
						t.carries[u] |= bit
					}
				}
			default:
				pos := make([]int32, len(t.ids))
				j := 0
				for u, id := range t.ids {
					if j < len(ids) && ids[j] == id {
						pos[u] = int32(j) //nolint:gosec // bounded by MaxObservationStreamValuesLength
						t.carries[u] |= bit
						j++
					} else {
						pos[u] = -1
					}
				}
				t.pos[i] = pos
				lastIDs, lastPos = ids, pos
			}
		}
		for id, v := range r.restValues() {
			if v != nil {
				u, _ := slices.BinarySearch(t.ids, id)
				t.carries[u] |= bit
			}
		}
	}
	if everywhere != 0 {
		for u := range t.carries {
			t.carries[u] |= everywhere
		}
	}
	return t
}

// restValues is what r holds outside columns.
func (r valuesRef) restValues() protocol.StreamValues {
	if r.cols != nil {
		return r.cols.rest
	}
	return r.values
}

// column returns where refs[i]'s columns hold ids[u], or -1.
func (t *columnTally) column(i, u int) int {
	if t.refs[i].cols == nil {
		return -1
	}
	if t.pos[i] == nil {
		return u
	}
	return int(t.pos[i][u])
}

// value returns refs[i]'s value for ids[u]. refs[i] must carry that stream.
func (t *columnTally) value(i, u int) protocol.StreamValue {
	if j := t.column(i, u); j >= 0 {
		return t.refs[i].cols.value(j)
	}
	return t.refs[i].restValues()[t.ids[u]]
}

// A view translates the union index only for observations with missing IDs.
type columnView struct {
	c   *decimalColumns
	pos []int32
}

func (t *columnTally) direct(keep uint64) []columnView {
	out := make([]columnView, 0, bits.OnesCount64(keep))
	for b := keep; b != 0; b &= b - 1 {
		i := bits.TrailingZeros64(b)
		if t.cols[i] == nil {
			return nil
		}
		out = append(out, columnView{t.cols[i], t.pos[i]})
	}
	return out
}

// mergeIDs returns the union of two ascending lists.
func mergeIDs(a, b []llotypes.StreamID) []llotypes.StreamID {
	out := make([]llotypes.StreamID, 0, max(len(a), len(b)))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] < b[j]:
			out = append(out, a[i])
			i++
		case a[i] > b[j]:
			out = append(out, b[j])
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	out = append(out, a[i:]...)
	return append(out, b[j:]...)
}

// tallyStreamValues appends each observation's values to the per-stream
// tally, in observation order.
func tallyStreamValues(byStream map[llotypes.StreamID][]streamContribution, refs []valuesRef) {
	for _, r := range refs {
		values := r.values
		if r.cols != nil {
			values = r.cols.streamValues()
		}
		for id, sv := range values {
			if sv == nil {
				continue
			}
			contributions := byStream[id]
			if len(contributions) == 1 {
				// A stream two observations carry usually comes from all of
				// them. Waiting for the second keeps one faulty oracle's junk
				// stream IDs from reserving a slot per oracle each. Faulty
				// oracles that share junk IDs still reserve them, about 10 MB
				// per pair at the stream value limit. Waiting for f+1 instead
				// would cost every honest stream the appends before it.
				contributions = slices.Grow(contributions, len(refs)-1)
			}
			byStream[id] = append(contributions, streamContribution{
				value:                  sv,
				cycleStartSeqNr:        r.cycleStartSeqNr,
				observedTimestampNanos: r.observedTimestampNanos,
			})
		}
	}
}

// freshColumns is a column tally after the freshness checks. It records
// which of each stream's contributions are kept.
type freshColumns struct {
	t    *columnTally
	keep []uint64
	// direct[u], when not nil, lists the columns of stream u's kept
	// contributions, in observation order. Streams
	// kept from the same observations share one list.
	direct  [][]columnView
	scratch []int64
	// decimals is medianOfDecimals' scratch.
	decimals []decimal.Decimal
}

// selectFreshColumns is selectFreshContributions for a column tally. A
// contribution's times are its observation's, so the window and age checks
// and the freshest-first order that leaveOutLagging sorts by are worked out
// once per observation. Each stream then finds its lagging contributions by
// walking that order over the observations that carry it. This gives the same
// order as a stable sort. Consecutive streams with the same carriers share
// the result, so when every observation carries every stream the work is
// done once. Memoizing by carrier set instead costs a sort and an allocation
// per set. When oracles each lack a few streams, nearly every stream has a
// set of its own.
func selectFreshColumns(t *columnTally, seqNr, roundTs uint64, window []uint64, roundInterval time.Duration, minContributions int) (*freshColumns, freshnessStats) {
	maxAge := uint64(MaxStreamValueAgeIntervals * roundInterval)                                    //nolint:gosec // G115 positive duration
	stats := freshnessStats{maxStreamValueAge: time.Duration(maxAge), roundInterval: roundInterval} //nolint:gosec // G115 bounded above
	var outside, old, indirect uint64
	var ts [64]uint64
	var order [64]int
	fresh := order[:0]
	for i, r := range t.refs {
		cycle, ok := agreedTimestampAt(window, seqNr, r.cycleStartSeqNr)
		if !ok {
			outside |= 1 << i
			continue
		}
		read := readTimestamp(r.observedTimestampNanos, cycle, roundTs)
		if maxAge > 0 && roundTs > read && roundTs-read > maxAge {
			old |= 1 << i
			continue
		}
		if t.cols[i] == nil || t.pos[i] != nil {
			indirect |= 1 << i
		}
		ts[i] = cycle
		fresh = append(fresh, i)
	}
	slices.SortStableFunc(fresh, func(i, j int) int {
		return cmp.Or(cmp.Compare(ts[j], ts[i]), cmp.Compare(t.refs[j].cycleStartSeqNr, t.refs[i].cycleStartSeqNr))
	})
	slack := uint64(roundInterval) * 3 / 2 //nolint:gosec // as in leaveOutLagging
	// If the oldest fresh cycle is within slack of the newest, no stream
	// leaves a contribution out. The per-stream check is then skipped, except
	// near the top of uint64, where ts+slack wraps as in leaveOutLagging.
	checkLag := roundInterval > 0 && minContributions > 0 && len(fresh) > minContributions
	if checkLag {
		newest, oldest := ts[fresh[0]], ts[fresh[len(fresh)-1]]
		checkLag = newest > math.MaxUint64-slack || oldest+slack < newest
	}
	f := &freshColumns{t: t, keep: make([]uint64, len(t.ids)), direct: make([][]columnView, len(t.ids)), scratch: make([]int64, 0, len(t.refs))}
	var last, keep uint64
	var direct []columnView
	for u, carriers := range t.carries {
		valid := carriers &^ (outside | old)
		if u == 0 || valid != last {
			last, keep = valid, valid
			if checkLag && bits.OnesCount64(valid) > minContributions {
				left := minContributions
				var pivot uint64
				for _, i := range fresh {
					bit := uint64(1) << i
					if valid&bit == 0 {
						continue
					}
					if left > 0 {
						left--
						pivot = ts[i]
					} else if ts[i]+slack < pivot {
						keep &^= bit
					}
				}
			}
			direct = nil
			// Reuse the full set even if one oracle added an extra ID.
			// Avoid allocating views for every sparse subset.
			if keep&indirect == 0 || keep == (uint64(1)<<len(t.refs))-1 {
				direct = t.direct(keep)
			}
		}
		f.keep[u], f.direct[u] = keep, direct
		stats.contributionsLagging += bits.OnesCount64(valid &^ keep)
		if carriers != valid {
			stats.staleByRounds += bits.OnesCount64(carriers & outside)
			stats.staleByTime += bits.OnesCount64(carriers & old)
			stats.contributionsStale += bits.OnesCount64(carriers &^ valid)
			stats.streamsFiltered++
		}
	}
	return f, stats
}

// values returns the kept contributions to sid as the per-stream tally would.
func (f *freshColumns) values(sid llotypes.StreamID) []protocol.StreamValue {
	u, ok := slices.BinarySearch(f.t.ids, sid)
	if !ok {
		return nil
	}
	out := make([]protocol.StreamValue, 0, bits.OnesCount64(f.keep[u]))
	for b := f.keep[u]; b != 0; b &= b - 1 {
		out = append(out, f.t.value(bits.TrailingZeros64(b), u))
	}
	return out
}

// median is MedianAggregatorV31 over sid's kept contributions. If each is a
// decimal whose coefficient fits an int64, or a quote whose benchmark does,
// and they all share an exponent, the median of the coefficients is exactly
// the decimal the generic median picks. Otherwise median uses
// medianOfDecimals. A nil result with ok=true means too few contributions.
// Only ok=false requires the generic aggregator.
func (f *freshColumns) median(sid llotypes.StreamID, minContributions int) (v protocol.StreamValue, ok bool) {
	u, found := slices.BinarySearch(f.t.ids, sid)
	if !found {
		return nil, true
	}
	keep := f.keep[u]
	if n := bits.OnesCount64(keep); n == 0 || n < minContributions {
		return nil, true
	}
	coefs := f.scratch[:0]
	if direct := f.direct[u]; direct != nil {
		var exp int32
		for i, view := range direct {
			j := u
			if view.pos != nil {
				j = int(view.pos[u])
				if j < 0 {
					return f.medianOfDecimals(u, minContributions)
				}
			}
			if i == 0 {
				exp = view.c.exp[j]
			} else if view.c.exp[j] != exp {
				return f.medianOfDecimals(u, minContributions)
			}
			coefs = append(coefs, view.c.coef[j])
		}
		slices.Sort(coefs)
		f.scratch = coefs
		return protocol.ToDecimal(decimal.New(coefs[len(coefs)/2], exp)), true
	}
	// Decoded exponents are within MaxDecimalExponent, so MinInt32 marks
	// that none has been seen yet.
	exp := int32(math.MinInt32)
	for b := keep; b != 0; b &= b - 1 {
		i := bits.TrailingZeros64(b)
		var coef int64
		var e int32
		if j := f.t.column(i, u); j >= 0 {
			coef, e = f.t.cols[i].coef[j], f.t.cols[i].exp[j]
		} else {
			// A value outside the columns counts by its decimal, or by its
			// benchmark if it is a quote. That decimal joins the coefficients
			// if it fits an int64.
			d, ok := decimalOrBenchmark(f.t.refs[i].restValues()[f.t.ids[u]])
			if !ok {
				return f.medianOfDecimals(u, minContributions)
			}
			c, fits := int64Coefficient(d)
			if !fits {
				return f.medianOfDecimals(u, minContributions)
			}
			coef, e = c, d.Exponent()
		}
		switch {
		case e == exp:
		case exp == math.MinInt32:
			exp = e
		default:
			return f.medianOfDecimals(u, minContributions)
		}
		coefs = append(coefs, coef)
	}
	slices.Sort(coefs)
	f.scratch = coefs
	return protocol.ToDecimal(decimal.New(coefs[len(coefs)/2], exp)), true
}

// medianOfDecimals takes the median of stream u's kept contributions when
// median cannot use their coefficients alone. If every contribution is a
// decimal or a quote, the generic aggregator takes the median of their
// decimals in contribution order, using a quote's benchmark. This function
// passes those decimals to protocol.MedianOfDecimalsV31 directly. A faulty
// oracle that sends such a value on every stream then costs each stream only
// a sort, not a boxed value per contribution and a tally by type. ok is false
// if a contribution has another type. The most common type then decides the
// result, so the caller runs the generic aggregator.
func (f *freshColumns) medianOfDecimals(u int, minContributions int) (protocol.StreamValue, bool) {
	ds := f.decimals[:0]
	for b := f.keep[u]; b != 0; b &= b - 1 {
		i := bits.TrailingZeros64(b)
		if j := f.t.column(i, u); j >= 0 {
			c := f.t.cols[i]
			ds = append(ds, decimal.New(c.coef[j], c.exp[j]))
			continue
		}
		d, ok := decimalOrBenchmark(f.t.refs[i].restValues()[f.t.ids[u]])
		if !ok {
			return nil, false
		}
		ds = append(ds, d)
	}
	f.decimals = ds
	v, err := protocol.MedianOfDecimalsV31(ds, minContributions)
	return v, err == nil
}

// decimalOrBenchmark is the decimal the median compares v by, if v is a
// decimal or a quote.
func decimalOrBenchmark(v protocol.StreamValue) (decimal.Decimal, bool) {
	switch v := v.(type) {
	case *protocol.Decimal:
		return v.Decimal(), true
	case *protocol.Quote:
		return v.Benchmark, true
	}
	return decimal.Decimal{}, false
}
