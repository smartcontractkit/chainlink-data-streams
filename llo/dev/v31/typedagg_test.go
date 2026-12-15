package llo

import (
	"context"

	"fmt"
	"math/big"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-data-streams/llo/dev/v31/llotest"
	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

const (
	rigSecond         = uint64(1_000_000_000)
	rigSecondDuration = time.Second
)

// Typed aggregation changes how a round is computed, never its result: the
// precursor and the replicated state must be byte for byte the same.
func TestTypedAggregation_SameRound(t *testing.T) {
	c := stateTransitionBenchCase{n: 7, f: 2, channels: 40, streams: 60, payloadStreamsPerChannel: 3}
	defs := benchChannelDefinitions(c)
	// Some channels take the mode of their payload streams, which the typed
	// path hands to the generic aggregator.
	for id, cd := range defs {
		if id%5 == 0 {
			for i := 2; i < len(cd.Streams); i++ {
				cd.Streams[i].Aggregator = llotypes.AggregatorMode
			}
			defs[id] = cd
		}
	}

	mixedRounds := 0
	for seed := range int64(60) {
		rng := rand.New(rand.NewSource(seed))
		plain := benchStateTransitionPlugin(c)
		plain.BlobPayloads = newBlobPayloadCache()
		plain.BlobPayloads.typed = false
		typed := benchStateTransitionPlugin(c)
		typed.BlobPayloads = newBlobPayloadCache()
		kvPlain, kvTyped := newMemKV(), newMemKV()
		blobs := llotest.NewBlobBroadcastFetcher()
		ctx := context.Background()

		bootstrap := make([]ocrtypes.AttributedObservation, c.n)
		for o := range c.n {
			bootstrap[o] = ao(o, nil)
		}
		for _, x := range []struct {
			p  *Plugin
			kv *memKV
		}{{plain, kvPlain}, {typed, kvTyped}} {
			_, err := x.p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, bootstrap, x.kv, blobs)
			require.NoError(t, err)
			require.NoError(t, writeChannelState(x.kv, 1, defs))
		}

		ts := uint64(1_000) * rigSecond
		for seqNr := uint64(2); seqNr < 14; seqNr++ {
			ts += rigSecond
			// Each round draws a scenario. Most rounds are the common case of
			// fresh plain decimals with one exponent per stream.
			scenario := rng.Intn(10)
			aos := make([]ocrtypes.AttributedObservation, c.n)
			for o := range c.n {
				values := make(protocol.StreamValues, c.streams+2)
				for s := range c.streams + 2 {
					id := llotypes.StreamID(s + 1) //nolint:gosec // bounded
					coef := int64(1_000_000 + s*1_000 + rng.Intn(50) - 25)
					exp := int32(-6)
					switch {
					case scenario == 1 && rng.Intn(4) == 0:
						// A scale that differs between oracles.
						coef *= 10
						exp = -7
					case scenario == 2 && o == 0 && s == 5:
						values[id] = protocol.ToDecimal(decimal.NewFromBigInt(new(big.Int).Lsh(big.NewInt(1), 80), -6))
						continue
					case scenario == 3 && o == 1 && s == 7:
						values[id] = &protocol.Quote{Bid: decimal.New(1, 0), Benchmark: decimal.New(2, 0), Ask: decimal.New(3, 0)}
						continue
					case scenario == 6 && rng.Intn(10) == 0:
						// Each oracle misses its own streams.
						continue
					case scenario == 4 && o == 2 && s%9 == 0:
						// A stream this oracle could not read, and one only it
						// reads, so its stream set differs at the same size.
						values[llotypes.StreamID(1000+s)] = protocol.ToDecimal(decimal.New(1, 0)) //nolint:gosec // bounded
						continue
					}
					if rng.Intn(10) == 0 {
						coef = -coef
					}
					if s%11 == 0 {
						// Ties, so the median picks between equal values.
						coef = 42
					}
					values[id] = protocol.ToDecimal(decimal.New(coef, exp))
				}
				cycle := seqNr - 1
				observed := ts
				if scenario == 5 || scenario == 6 {
					switch o {
					case 0:
						if back := uint64(rng.Intn(MaxStreamValueAgeRounds + 2)); back < cycle { //nolint:gosec // bounded
							cycle -= back
						}
					case 1:
						observed = ts - uint64(rng.Intn(5))*rigSecond //nolint:gosec // bounded
					}
				}
				if scenario == 9 && o < c.f {
					// Faulty oracles send values that leave the int64 columns
					// on every stream, either quotes or coefficients wider
					// than int64 at other exponents.
					for id, v := range values {
						d := v.(*protocol.Decimal).Decimal()
						if o == 0 {
							values[id] = &protocol.Quote{Bid: d, Benchmark: d, Ask: d}
						} else {
							values[id] = protocol.ToDecimal(decimal.NewFromBigInt(new(big.Int).Lsh(d.Coefficient(), 70), int32(rng.Intn(5)-12))) //nolint:gosec // bounded
						}
					}
				}
				encode := compressedColumnarBlob
				if scenario == 7 && o == 3 {
					encode = marshalStreamValues
				}
				blobValues := []protocol.StreamValues{values}
				if scenario == 8 && o < c.f {
					// An observation naming two blobs. The second overrides a
					// third of the streams with other values and carries one
					// stream the first lacks.
					over := protocol.StreamValues{llotypes.StreamID(2000 + o): protocol.ToDecimal(decimal.New(5, 0))} //nolint:gosec // bounded
					for id, v := range values {
						if id%3 != 0 {
							continue
						}
						d := v.(*protocol.Decimal).Decimal()
						switch id % 4 {
						case 0:
							over[id] = protocol.ToDecimal(decimal.New(d.Coefficient().Int64()+7, d.Exponent()))
						case 1:
							over[id] = &protocol.Quote{Bid: d, Benchmark: d, Ask: d}
						case 2:
							over[id] = protocol.ToDecimal(decimal.NewFromBigInt(new(big.Int).Lsh(d.Coefficient(), 70), d.Exponent()))
						default:
							over[id] = protocol.ToDecimal(decimal.New(d.Coefficient().Int64(), d.Exponent()-1))
						}
					}
					blobValues = append(blobValues, over)
				}
				var handles [][]byte
				for k, bv := range blobValues {
					enc := encode
					if k == 1 && o == 1 {
						enc = marshalStreamValues
					}
					payload, err := enc(bv, cycle, observed)
					require.NoError(t, err)
					h, err := blobs.BroadcastBlob(ctx, payload, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: seqNr + 10})
					require.NoError(t, err)
					hb, err := h.MarshalBinary()
					require.NoError(t, err)
					handles = append(handles, hb)
				}
				obs, err := encodeObservation(Observation{
					ObservationTimestampNanoseconds: ts,
					SupportedReportFormats:          formatSet(llotypes.ReportFormatEVMABIEncodeUnpacked),
				}, handles)
				require.NoError(t, err)
				aos[o] = ao(o, obs)
			}
			columns, uniform := typed.columnsWouldApply(ctx, seqNr, aos, blobs)
			require.True(t, columns, "seed %d seqNr %d scenario %d took the map path", seed, seqNr, scenario)
			if !uniform {
				mixedRounds++
			}
			want, err := plain.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, aos, kvPlain, blobs)
			require.NoError(t, err)
			got, err := typed.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, aos, kvTyped, blobs)
			require.NoError(t, err)
			require.Equal(t, []byte(want), []byte(got), "seed %d seqNr %d scenario %d", seed, seqNr, scenario)
		}
		require.Equal(t, kvPlain.m, kvTyped.m, "seed %d", seed)
	}
	// Rounds in which oracles carried different streams.
	require.Greater(t, mixedRounds, 60)
}

// A negative zero takes the generic median, which sorts it below zero and
// returns it with its sign. A typed node that read it as an int64 zero would
// report another value than an untyped one.
func TestTypedAggregation_NegativeZero(t *testing.T) {
	c := stateTransitionBenchCase{n: 4, f: 1, channels: 4, streams: 4, payloadStreamsPerChannel: 3}
	defs := benchChannelDefinitions(c)
	blobs := llotest.NewBlobBroadcastFetcher()
	ctx := context.Background()
	var precursors [2][][]byte
	var kvs [2]*memKV
	for k, typed := range []bool{false, true} {
		p := benchStateTransitionPlugin(c)
		p.BlobPayloads = newBlobPayloadCache()
		p.BlobPayloads.typed = typed
		kvs[k] = newMemKV()
		_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, emptyRound(), kvs[k], blobs)
		require.NoError(t, err)
		require.NoError(t, writeChannelState(kvs[k], 1, defs))
		ts := uint64(1_000) * rigSecond
		for seqNr := uint64(2); seqNr < 4; seqNr++ {
			ts += rigSecond
			aos := make([]ocrtypes.AttributedObservation, c.n)
			for o := range c.n {
				// Honest -1, -1 and 1 put the faulty oracle's value at the
				// median. It writes the proto codec, the only one that
				// carries a negative zero.
				d, encode := decimal.New(-1, -6), compressedColumnarBlob
				switch o {
				case 2:
					d = decimal.New(1, -6)
				case 3:
					d, encode = negativeZero(-6), marshalStreamValues
				}
				sv := protocol.StreamValues{}
				for s := llotypes.StreamID(1); s <= llotypes.StreamID(c.streams+2); s++ {
					sv[s] = protocol.ToDecimal(d)
				}
				payload, err := encode(sv, seqNr-1, ts)
				require.NoError(t, err)
				h, err := blobs.BroadcastBlob(ctx, payload, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: seqNr + 10})
				require.NoError(t, err)
				hb, err := h.MarshalBinary()
				require.NoError(t, err)
				obs, err := encodeObservation(Observation{
					ObservationTimestampNanoseconds: ts,
					SupportedReportFormats:          formatSet(llotypes.ReportFormatEVMABIEncodeUnpacked),
				}, [][]byte{hb})
				require.NoError(t, err)
				aos[o] = ao(o, obs)
			}
			out, err := p.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, aos, kvs[k], blobs)
			require.NoError(t, err)
			precursors[k] = append(precursors[k], out)
		}
	}
	require.Equal(t, precursors[0], precursors[1])
	require.Equal(t, kvs[0].m, kvs[1].m)
}

// columnsWouldApply reports whether the round's observations tally as columns,
// and whether every stream then has the same contributors.
func (p *Plugin) columnsWouldApply(ctx context.Context, seqNr uint64, aos []ocrtypes.AttributedObservation, bf ocr3_1types.BlobFetcher) (columns, uniform bool) {
	tally, err := p.fetchBlobsDecodeValidateAndTallyObservations(ctx, seqNr, aos, bf, false)
	if err != nil || tally.columns == nil {
		return false, false
	}
	for _, c := range tally.columns.carries {
		if c != tally.columns.carries[0] {
			return true, false
		}
	}
	return true, true
}

// Over random observations that carry different streams, some outside
// columns and some as maps, the column tally keeps and counts what the
// per-stream tally does.
func TestTallyColumnsMatchesPerStream(t *testing.T) {
	const seqNr = 20
	roundTs := 100 * rigSecond
	var window []uint64
	for s := uint64(0); s < agreedTimestampWindow; s++ {
		window = append(window, roundTs-(agreedTimestampWindow-1-s)*rigSecond)
	}
	rng := rand.New(rand.NewSource(1))
	merged, direct := 0, 0
	for iter := range 500 {
		var refs []valuesRef
		// A third of rounds carry the same streams everywhere, the common
		// case the median reads directly.
		same := rng.Intn(3) == 0
		for range 1 + rng.Intn(9) {
			sv := protocol.StreamValues{}
			for id := llotypes.StreamID(1); id <= 24; id++ {
				switch rng.Intn(12) {
				case 0:
					if same {
						sv[id] = protocol.ToDecimal(decimal.New(rng.Int63n(9)-4, -int32(rng.Intn(2))))
						break
					}
					continue
				case 1:
					if same {
						sv[id] = protocol.ToDecimal(decimal.New(rng.Int63n(9)-4, 0))
						break
					}
					sv[id] = &protocol.Quote{Bid: decimal.New(1, 0), Benchmark: decimal.New(rng.Int63n(5), 0), Ask: decimal.New(3, 0)}
				case 2:
					if same {
						sv[id] = protocol.ToDecimal(decimal.New(rng.Int63n(9)-4, 0))
						break
					}
					sv[id] = protocol.ToDecimal(decimal.NewFromBigInt(new(big.Int).Lsh(big.NewInt(rng.Int63n(3)+1), 70), -2))
				default:
					sv[id] = protocol.ToDecimal(decimal.New(rng.Int63n(9)-4, -int32(rng.Intn(2))))
				}
			}
			if !same && rng.Intn(3) == 0 {
				// Some observations carry a stream only they read.
				sv[llotypes.StreamID(30+rng.Intn(4))] = protocol.ToDecimal(decimal.New(rng.Int63n(9), 0)) //nolint:gosec // bounded
			}
			cycle := uint64(seqNr - 1)
			if rng.Intn(4) == 0 {
				cycle = seqNr - 1 - uint64(rng.Intn(MaxStreamValueAgeRounds+2)) //nolint:gosec // bounded
			}
			observed := roundTs - uint64(rng.Intn(3))*rigSecond //nolint:gosec // bounded
			r := valuesRef{values: sv, cycleStartSeqNr: cycle, observedTimestampNanos: observed}
			if same || rng.Intn(5) != 0 {
				payload, err := encodeColumnarBlobPayload(sv, cycle, observed)
				require.NoError(t, err)
				entry, err := decodeColumnarBlobPayloadAs(payload[1:], maxDecompressedBlobPayloadBytes, true)
				require.NoError(t, err)
				r.values, r.cols = entry.values, entry.cols
			}
			refs = append(refs, r)
		}
		min := 1 + rng.Intn(3)
		byStream := map[llotypes.StreamID][]streamContribution{}
		tallyStreamValues(byStream, refs)
		want, wantStats := selectFreshContributions(byStream, seqNr, roundTs, window, rigSecondDuration, min)
		tally := tallyColumns(refs)
		if tally == nil {
			continue
		}
		merged++
		require.True(t, slices.IsSorted(tally.ids))
		require.Len(t, tally.ids, len(byStream), "iter %d", iter)
		fresh, gotStats := selectFreshColumns(tally, seqNr, roundTs, window, rigSecondDuration, min)
		require.Equal(t, wantStats, gotStats, "iter %d", iter)
		for id, values := range want {
			if u, _ := slices.BinarySearch(tally.ids, id); fresh.direct[u] != nil {
				direct++
			}
			require.Equal(t, values, fresh.values(id), "iter %d stream %d", iter, id)
			if m, ok := fresh.median(id, min); ok {
				wantMedian, err := protocol.MedianAggregatorV31(values, min)
				if len(values) < min {
					require.Error(t, err)
					require.Nil(t, m)
					continue
				}
				require.NoError(t, err)
				require.Equal(t, wantMedian, m, "iter %d stream %d", iter, id)
			}
		}
	}
	require.Greater(t, merged, 300)
	require.Greater(t, direct, 1000)
}

func TestOverlayColumnsMatchesMapCopy(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	value := func() protocol.StreamValue {
		switch rng.Intn(6) {
		case 0:
			return nil
		case 1:
			return &protocol.Quote{Bid: decimal.New(1, 0), Benchmark: decimal.New(int64(rng.Intn(9)), 0), Ask: decimal.New(3, 0)}
		case 2:
			return protocol.ToDecimal(decimal.NewFromBigInt(new(big.Int).Lsh(big.NewInt(int64(rng.Intn(9)+1)), 70), -3))
		default:
			return protocol.ToDecimal(decimal.New(int64(rng.Intn(2000)-1000), int32(rng.Intn(5)-2))) //nolint:gosec // bounded
		}
	}
	values := func() protocol.StreamValues {
		out := protocol.StreamValues{}
		for range rng.Intn(30) {
			out[llotypes.StreamID(rng.Intn(40))] = value() //nolint:gosec // bounded
		}
		return out
	}
	for range 2000 {
		av, bv := values(), values()
		a, b := columnsOf(av), columnsOf(bv)
		require.Equal(t, decimalStrings(av), decimalStrings(a.streamValues()), "columnsOf keeps every value")

		want := protocol.StreamValues{}
		for id, v := range av {
			want[id] = v
		}
		for id, v := range bv {
			want[id] = v
		}
		got := overlayColumns(a, b)
		require.Equal(t, decimalStrings(want), decimalStrings(got.streamValues()))
		require.True(t, slices.IsSorted(got.ids))
		for id := range got.rest {
			_, inColumns := slices.BinarySearch(got.ids, id)
			require.False(t, inColumns, "stream %d is in both columns and rest", id)
		}
		require.Equal(t, decimalStrings(av), decimalStrings(a.streamValues()), "the base is not written")
		require.Equal(t, decimalStrings(bv), decimalStrings(b.streamValues()), "the overlay is not written")
	}
}

// decimalStrings is values in a form that compares by value, whatever the
// decimals' internal representation.
func decimalStrings(values protocol.StreamValues) map[llotypes.StreamID]string {
	out := make(map[llotypes.StreamID]string, len(values))
	for id, v := range values {
		switch v := v.(type) {
		case nil:
			out[id] = "nil"
		case *protocol.Decimal:
			d := v.Decimal()
			out[id] = fmt.Sprintf("decimal %se%d", d.Coefficient(), d.Exponent())
		case *protocol.Quote:
			out[id] = fmt.Sprintf("quote %s %s %s", v.Bid, v.Benchmark, v.Ask)
		default:
			out[id] = fmt.Sprintf("%T %v", v, v)
		}
	}
	return out
}

func TestDecodeColumnarTyped(t *testing.T) {
	sv := protocol.StreamValues{
		3: protocol.ToDecimal(decimal.New(-12345, -4)),
		1: protocol.ToDecimal(decimal.New(1<<62, 3)),
		9: protocol.ToDecimal(decimal.New(0, 0)),
	}
	payload, err := encodeColumnarBlobPayload(sv, 4, 99)
	require.NoError(t, err)
	entry, err := decodeColumnarBlobPayloadAs(payload[1:], maxDecompressedBlobPayloadBytes, true)
	require.NoError(t, err)
	require.NotNil(t, entry.cols)
	require.Nil(t, entry.values)
	plain, err := decodeColumnarBlobPayload(payload[1:], maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)
	require.Nil(t, plain.cols)
	assert.Equal(t, plain.values, entry.streamValues())
	assert.Equal(t, plain.size, entry.size)

	// Anything but int64-sized plain decimals goes in the map beside the
	// columns.
	for name, extra := range map[string]protocol.StreamValue{
		"escaped": protocol.ToDecimal(decimal.NewFromBigInt(new(big.Int).Lsh(big.NewInt(1), 70), 0)),
		"quote":   &protocol.Quote{Bid: decimal.New(1, 0), Benchmark: decimal.New(1, 0), Ask: decimal.New(1, 0)},
		"stamped": &protocol.TimestampedStreamValue{ObservedAtNanoseconds: 5, StreamValue: protocol.ToDecimal(decimal.New(1, 0))},
	} {
		with := protocol.StreamValues{20: extra}
		for k, v := range sv {
			with[k] = v
		}
		payload, err := encodeColumnarBlobPayload(with, 4, 99)
		require.NoError(t, err)
		entry, err := decodeColumnarBlobPayloadAs(payload[1:], maxDecompressedBlobPayloadBytes, true)
		require.NoError(t, err, name)
		require.NotNil(t, entry.cols, name)
		assert.Equal(t, []llotypes.StreamID{1, 3, 9}, entry.cols.ids, name)
		assert.Equal(t, protocol.StreamValues{20: extra}, entry.cols.rest, name)
		plain, err := decodeColumnarBlobPayload(payload[1:], maxDecompressedBlobPayloadBytes)
		require.NoError(t, err)
		assert.Equal(t, plain.values, entry.streamValues(), name)
	}
}

func TestTallySharedLayoutWithWideValue(t *testing.T) {
	wide := protocol.ToDecimal(decimal.NewFromBigInt(new(big.Int).Lsh(big.NewInt(1), 80), -9))
	var refs []valuesRef
	for i := range 3 {
		sv := protocol.StreamValues{1: wide, 2: protocol.ToDecimal(decimal.New(int64(10+i), -1)), 3: protocol.ToDecimal(decimal.New(1, 0))}
		payload, err := encodeColumnarBlobPayload(sv, 1, 1)
		require.NoError(t, err)
		e, err := decodeColumnarBlobPayloadAs(payload[1:], maxDecompressedBlobPayloadBytes, true)
		require.NoError(t, err)
		require.NotNil(t, e.cols)
		refs = append(refs, valuesRef{cols: e.cols, cycleStartSeqNr: 1})
	}
	f, _ := selectFreshColumns(tallyColumns(refs), 1, 1, []uint64{1}, 0, 3)
	require.Same(t, &f.t.pos[0][0], &f.t.pos[1][0])
	require.NotNil(t, f.direct[1])
	got, ok := f.median(2, 3)
	require.True(t, ok)
	require.Equal(t, protocol.ToDecimal(decimal.New(11, -1)), got)
	require.Equal(t, []protocol.StreamValue{wide, wide, wide}, f.values(1))
}

func TestTallyOneExtraStream(t *testing.T) {
	a := &decimalColumns{ids: []llotypes.StreamID{1, 3}, coef: []int64{10, 30}, exp: []int32{0, 0}}
	b := &decimalColumns{ids: []llotypes.StreamID{1, 2, 3}, coef: []int64{10, 20, 40}, exp: []int32{0, 0, 0}}
	refs := []valuesRef{{cols: a, cycleStartSeqNr: 1}, {cols: b, cycleStartSeqNr: 1}, {cols: b, cycleStartSeqNr: 1}}
	f, _ := selectFreshColumns(tallyColumns(refs), 1, 1, []uint64{1}, 0, 3)
	require.NotNil(t, f.direct[2])
	got, ok := f.median(3, 3)
	require.True(t, ok)
	require.Equal(t, protocol.ToDecimal(decimal.New(40, 0)), got)
	got, ok = f.median(2, 3)
	require.True(t, ok)
	require.Nil(t, got)
}

func TestSparseColumnTallyUsesMaps(t *testing.T) {
	var refs []valuesRef
	for id := llotypes.StreamID(1); id <= 8; id++ {
		refs = append(refs, valuesRef{cols: &decimalColumns{ids: []llotypes.StreamID{id}, coef: []int64{int64(id)}, exp: []int32{0}}})
	}
	require.Nil(t, tallyColumns(refs))
	byStream := make(map[llotypes.StreamID][]streamContribution)
	tallyStreamValues(byStream, refs)
	for id := llotypes.StreamID(1); id <= 8; id++ {
		require.Len(t, byStream[id], 1)
		require.Equal(t, protocol.ToDecimal(decimal.New(int64(id), 0)), byStream[id][0].value)
	}
}

func TestWideDecimalMapFallback(t *testing.T) {
	wide := protocol.ToDecimal(decimal.NewFromBigInt(new(big.Int).Lsh(big.NewInt(1), 80), -9))
	for _, sv := range []protocol.StreamValues{{1: wide}, {1: wide, 2: protocol.ToDecimal(decimal.New(10, -2))}} {
		payload, err := encodeColumnarBlobPayload(sv, 1, 1)
		require.NoError(t, err)
		e, err := decodeColumnarBlobPayloadAs(payload[1:], maxDecompressedBlobPayloadBytes, true)
		require.NoError(t, err)
		require.Nil(t, e.cols)
		require.Equal(t, sv, e.values)
	}
}

func TestSharedMedianAtQuorum(t *testing.T) {
	p := benchStateTransitionPlugin(stateTransitionBenchCases[2])
	const agg = llotypes.AggregatorMedian
	cd := llotypes.ChannelDefinition{Streams: []llotypes.Stream{{StreamID: 1, Aggregator: agg}}}
	defs := llotypes.ChannelDefinitions{1: cd, 2: cd}
	type carry = map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue
	prev := &protocol.TimestampedStreamValue{ObservedAtNanoseconds: 1, StreamValue: protocol.ToDecimal(decimal.NewFromInt(99))}
	for _, n := range []int{20, 21} {
		refs := make([]valuesRef, n)
		for i := range refs {
			refs[i] = valuesRef{cols: &decimalColumns{ids: []llotypes.StreamID{1}, coef: []int64{int64(i)}, exp: []int32{0}}, cycleStartSeqNr: 1}
		}
		fresh, _ := selectFreshColumns(tallyColumns(refs), 1, 1, []uint64{1}, 0, p.minContributions())
		for _, prior := range []carry{nil, {1: {agg: prev}}} {
			out, next := protocol.StreamAggregates{}, carry{}
			require.NoError(t, p.aggregate(prior, next, defs, nil, fresh, out, nil, historyRequirements{}, 2))
			if n == 21 {
				require.Equal(t, protocol.ToDecimal(decimal.NewFromInt(10)), out[1][agg])
				require.Empty(t, next)
			} else if prior != nil {
				require.Same(t, prev, out[1][agg])
				require.Equal(t, prior, next)
			} else {
				require.NotContains(t, out[1], agg)
				require.Empty(t, next)
			}
		}
	}
}
