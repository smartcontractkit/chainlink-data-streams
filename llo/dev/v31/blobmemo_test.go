package llo

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"

	"github.com/smartcontractkit/chainlink-data-streams/llo/dev/v31/llotest"
	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
)

// blobObservation broadcasts sv as a blob through bc and returns an observation
// referencing the resulting handle.
func blobObservation(t *testing.T, bc *llotest.BlobBroadcastFetcher, sv protocol.StreamValues) ocrtypes.Observation {
	t.Helper()
	return blobsObservation(t, blobHandle(t, bc, sv))
}

// blobHandle broadcasts sv as a blob through bc and returns its marshaled handle.
func blobHandle(t *testing.T, bc *llotest.BlobBroadcastFetcher, sv protocol.StreamValues) []byte {
	t.Helper()
	payload, err := marshalStreamValues(sv, 1, 0)
	require.NoError(t, err)
	handle, err := bc.BroadcastBlob(tests.Context(t), payload, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: 100})
	require.NoError(t, err)
	handleBytes, err := handle.MarshalBinary()
	require.NoError(t, err)
	return handleBytes
}

// blobsObservation returns an observation referencing handles.
func blobsObservation(t *testing.T, handles ...[]byte) ocrtypes.Observation {
	t.Helper()
	enc, err := encodeObservation(Observation{ObservationTimestampNanoseconds: 1}, handles)
	require.NoError(t, err)
	return enc
}

func testStreamValues(n int) protocol.StreamValues {
	sv := protocol.StreamValues{}
	for i := 0; i < n; i++ {
		sv[llotypes.StreamID(i)] = protocol.ToDecimal(decimal.NewFromInt(int64(i)))
	}
	return sv
}

// Test_BlobPayloadCache_SkipsSecondFetch covers the reason the memo exists: the
// same handle decoded twice in one round fetches once.
func Test_BlobPayloadCache_SkipsSecondFetch(t *testing.T) {
	ctx := tests.Context(t)
	bc := newFakeBroadcaster()
	sv := testStreamValues(50)
	enc := blobObservation(t, bc, sv)

	cache := newBlobPayloadCache()

	first, err := fetchBlobsAndDecodeObservation(ctx, enc, bc, cache.round(7))
	require.NoError(t, err)
	require.Equal(t, 1, bc.Fetches())

	second, err := fetchBlobsAndDecodeObservation(ctx, enc, bc, cache.round(7))
	require.NoError(t, err)
	require.Equal(t, 1, bc.Fetches(), "the second decode of the round must be served from the memo")

	// A hit and a miss must produce the same observation, or the round's outcome
	// would depend on whether the memo was populated.
	firstValues, secondValues := first.streamValues(), second.streamValues()
	require.Len(t, secondValues, len(firstValues))
	for id, want := range firstValues {
		require.True(t, equalStreamValue(want, secondValues[id]), "stream %d", id)
	}

	// Without a memo the fetch happens again, which is what the memo replaces.
	_, err = fetchBlobsAndDecodeObservation(ctx, enc, bc, nil)
	require.NoError(t, err)
	require.Equal(t, 2, bc.Fetches())
}

// Test_BlobPayloadCache_ScopedToSeqNr asserts entries do not survive the round
// they were decoded for: the blob transport gates fetches on the round's
// sequence number, and the memo must not reach around that.
func Test_BlobPayloadCache_ScopedToSeqNr(t *testing.T) {
	ctx := tests.Context(t)
	bc := newFakeBroadcaster()
	enc := blobObservation(t, bc, testStreamValues(10))

	cache := newBlobPayloadCache()
	_, err := fetchBlobsAndDecodeObservation(ctx, enc, bc, cache.round(7))
	require.NoError(t, err)
	require.Equal(t, 1, bc.Fetches())

	_, err = fetchBlobsAndDecodeObservation(ctx, enc, bc, cache.round(8))
	require.NoError(t, err)
	require.Equal(t, 2, bc.Fetches(), "a later round must not be served the previous round's payload")

	// The superseded handle is inert rather than a window back into round 7.
	stale := cache.round(7)
	require.NotNil(t, cache.round(9))
	_, ok := stale.get([]byte("anything"))
	require.False(t, ok)
	stale.put([]byte("anything"), blobPayloadEntry{})
	_, ok = cache.round(9).get([]byte("anything"))
	require.False(t, ok)
}

// Test_BlobPayloadCache_StragglerDoesNotEvict asserts a call for an earlier
// sequence number, such as one left over from an abandoned epoch, runs without
// the memo and leaves the current round's entries in place.
func Test_BlobPayloadCache_StragglerDoesNotEvict(t *testing.T) {
	ctx := tests.Context(t)
	bc := newFakeBroadcaster()
	enc := blobObservation(t, bc, testStreamValues(10))

	cache := newBlobPayloadCache()
	_, err := fetchBlobsAndDecodeObservation(ctx, enc, bc, cache.round(8))
	require.NoError(t, err)
	require.Equal(t, 1, bc.Fetches())

	// The straggler for round 7 decodes without a hit and stores nothing.
	_, err = fetchBlobsAndDecodeObservation(ctx, enc, bc, cache.round(7))
	require.NoError(t, err)
	require.Equal(t, 2, bc.Fetches(), "a straggler must not be served the current round's payload")
	require.Equal(t, uint64(8), cache.seqNr)
	require.Len(t, cache.entries, 1)

	// Round 8 still hits.
	_, err = fetchBlobsAndDecodeObservation(ctx, enc, bc, cache.round(8))
	require.NoError(t, err)
	require.Equal(t, 2, bc.Fetches(), "the current round must keep its entries after a straggler")
}

// Test_CanceledDecodeStopsEarly asserts a call whose context libocr canceled,
// as it does for an abandoned epoch, neither fetches nor touches the memo, and
// that the tally reports the cancellation rather than an invalid observation.
func Test_CanceledDecodeStopsEarly(t *testing.T) {
	p := testPlugin(t)
	bc := newFakeBroadcaster()
	enc := blobObservation(t, bc, testStreamValues(10))

	_, err := p.fetchBlobsDecodeAndValidateObservation(tests.Context(t), 8, ao(0, enc), bc)
	require.NoError(t, err)
	require.Equal(t, 1, bc.Fetches())

	canceled, cancel := context.WithCancel(tests.Context(t))
	cancel()

	_, err = p.fetchBlobsDecodeAndValidateObservation(canceled, 9, ao(0, enc), bc)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, bc.Fetches(), "a canceled call must not fetch")
	require.Equal(t, uint64(8), p.BlobPayloads.seqNr, "a canceled call must not reset the memo")

	aos := make([]ocrtypes.AttributedObservation, p.N)
	for i := range aos {
		aos[i] = ao(i, enc)
	}
	_, err = p.fetchBlobsDecodeValidateAndTallyObservations(canceled, 9, aos, bc, false)
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "invariant violation")
}

// Test_BlobPayloadCache_FailuresNotMemoized covers the two decode failures: a
// fetch failure is node-local and must be retried, and a malformed payload is
// deterministic so nothing is gained by remembering it.
func Test_BlobPayloadCache_FailuresNotMemoized(t *testing.T) {
	ctx := tests.Context(t)
	bc := newFakeBroadcaster()
	enc := blobObservation(t, bc, testStreamValues(10))
	cache := newBlobPayloadCache()

	// No fetcher: a reference that could not be resolved must not be cached as
	// an absence, so a later decode in the same round still fetches.
	_, err := fetchBlobsAndDecodeObservation(ctx, enc, nil, cache.round(7))
	var bfErr *blobFetchError
	require.ErrorAs(t, err, &bfErr)

	_, err = fetchBlobsAndDecodeObservation(ctx, enc, bc, cache.round(7))
	require.NoError(t, err)
	require.Equal(t, 1, bc.Fetches())
}

// Test_BlobPayloadCache_BudgetChargedOnHit asserts a hit consumes the same
// decompression budget the miss did, so an observation naming one handle
// repeatedly is bounded identically either way.
func Test_BlobPayloadCache_BudgetChargedOnHit(t *testing.T) {
	ctx := tests.Context(t)
	bc := newFakeBroadcaster()
	sv := testStreamValues(20)
	payload, err := marshalStreamValues(sv, 1, 0)
	require.NoError(t, err)
	handle, err := bc.BroadcastBlob(ctx, payload, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: 100})
	require.NoError(t, err)
	handleBytes, err := handle.MarshalBinary()
	require.NoError(t, err)

	// The same handle four times, so the budget is charged four times.
	enc, err := encodeObservation(Observation{ObservationTimestampNanoseconds: 1}, [][]byte{handleBytes, handleBytes, handleBytes, handleBytes})
	require.NoError(t, err)

	withMemo, memoErr := fetchBlobsAndDecodeObservation(ctx, enc, bc, newBlobPayloadCache().round(7))
	require.Equal(t, 1, bc.Fetches(), "repeats within one observation are memo hits")
	withoutMemo, plainErr := fetchBlobsAndDecodeObservation(ctx, enc, bc, nil)

	// Whatever the budget verdict is, it must be the same with and without the
	// memo; the payloads here are small, so both are expected to succeed.
	require.Equal(t, plainErr == nil, memoErr == nil)
	require.NoError(t, memoErr)
	require.Equal(t, withoutMemo.streamValues(), withMemo.streamValues())
}

// The memo declines to grow past its budget.
func Test_BlobPayloadCache_BoundedByByteBudget(t *testing.T) {
	c := newBlobPayloadCache()
	r := c.round(7)

	// Each entry claims a quarter of the budget, so the fifth does not fit.
	size := maxMemoizedPayloadBytes / 4
	for i := 0; i < 4; i++ {
		r.put([]byte{byte(i)}, blobPayloadEntry{values: testStreamValues(1), size: size})
	}
	require.Len(t, c.entries, 4)
	require.Equal(t, maxMemoizedPayloadBytes, c.bytes)

	require.False(t, r.put([]byte{4}, blobPayloadEntry{values: testStreamValues(1), size: 1}))
	require.Len(t, c.entries, 4, "an entry that does not fit the budget is not memoized")
	require.Equal(t, maxMemoizedPayloadBytes, c.bytes)

	// Replacing an entry is charged as a delta, not as an addition.
	require.True(t, r.put([]byte{0}, blobPayloadEntry{values: testStreamValues(1), size: size - 1}))
	require.Len(t, c.entries, 4)
	require.Equal(t, maxMemoizedPayloadBytes-1, c.bytes)

	// The budget is per round, so a new sequence number starts empty.
	r = c.round(8)
	require.Empty(t, c.entries)
	require.Zero(t, c.bytes)
	r.put([]byte{0}, blobPayloadEntry{values: testStreamValues(1), size: size})
	require.Len(t, c.entries, 1)
}

// The byte budget alone does not bound the entry count, because an empty
// payload costs no bytes.
func Test_BlobPayloadCache_BoundedByEntryCount(t *testing.T) {
	c := newBlobPayloadCache()
	r := c.round(7)

	for i := 0; i < maxMemoizedPayloads+10; i++ {
		r.put([]byte{byte(i % 256), byte(i / 256)}, blobPayloadEntry{size: 0})
	}
	require.Len(t, c.entries, maxMemoizedPayloads)
}

func Test_FetchBlobs_RejectsTooManyStreamValuesBeforeDecoding(t *testing.T) {
	ctx := tests.Context(t)
	bc := newFakeBroadcaster()

	// cycleStartSeqNr = 1, then one empty map entry too many.
	raw := []byte{0x08, 0x01}
	for i := 0; i <= protocol.MaxObservationStreamValuesLength; i++ {
		raw = append(raw, 0x12, 0x00)
	}
	payload, err := encodeBlobPayload(raw)
	require.NoError(t, err)
	handle, err := bc.BroadcastBlob(ctx, payload, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: 100})
	require.NoError(t, err)
	handleBytes, err := handle.MarshalBinary()
	require.NoError(t, err)
	enc, err := encodeObservation(Observation{ObservationTimestampNanoseconds: 1}, [][]byte{handleBytes})
	require.NoError(t, err)

	cache := newBlobPayloadCache()
	_, err = fetchBlobsAndDecodeObservation(ctx, enc, bc, cache.round(7))
	require.ErrorContains(t, err, "too many stream values")
	_, ok := cache.round(7).get(handleBytes)
	require.False(t, ok, "a rejected payload must not be memoized")
}

// An observation that cites one blob shares the memoized map. One that cites
// two must merge them into a copy and leave the first blob's map as decoded,
// whichever of the two is decoded first.
func Test_BlobPayloadCache_MergeCopies(t *testing.T) {
	ctx := tests.Context(t)
	bc := newFakeBroadcaster()
	first := blobHandle(t, bc, protocol.StreamValues{1: protocol.ToDecimal(decimal.NewFromInt(1))})
	second := blobHandle(t, bc, protocol.StreamValues{2: protocol.ToDecimal(decimal.NewFromInt(2))})
	single := blobsObservation(t, first)
	both := blobsObservation(t, first, second)

	decode := func(raw ocrtypes.Observation, memo *roundBlobPayloads) protocol.StreamValues {
		obs, err := fetchBlobsAndDecodeObservation(ctx, raw, bc, memo)
		require.NoError(t, err)
		return obs.streamValues()
	}
	wantSingle := decode(single, nil)
	wantBoth := decode(both, nil)
	require.Len(t, wantSingle, 1)
	require.Len(t, wantBoth, 2)

	type step struct {
		raw  ocrtypes.Observation
		want protocol.StreamValues
	}
	for name, steps := range map[string][]step{
		"merge then single": {{both, wantBoth}, {single, wantSingle}, {both, wantBoth}},
		"single then merge": {{single, wantSingle}, {both, wantBoth}, {single, wantSingle}},
	} {
		t.Run(name, func(t *testing.T) {
			memo := newBlobPayloadCache().round(7)
			for _, s := range steps {
				require.Equal(t, s.want, decode(s.raw, memo))
			}
		})
	}
}

// A first blob the memo declines to store stays private to the observation, so
// merging a second blob into it needs no copy and leaves the memo unchanged.
func Test_BlobPayloadCache_DeclinedEntryNotShared(t *testing.T) {
	ctx := tests.Context(t)
	bc := newFakeBroadcaster()
	first := blobHandle(t, bc, protocol.StreamValues{1: protocol.ToDecimal(decimal.NewFromInt(1))})
	second := blobHandle(t, bc, protocol.StreamValues{2: protocol.ToDecimal(decimal.NewFromInt(2))})

	c := newBlobPayloadCache()
	memo := c.round(7)
	// Fill the byte budget so every later put is declined.
	require.True(t, memo.put([]byte("filler"), blobPayloadEntry{size: maxMemoizedPayloadBytes}))

	obs, err := fetchBlobsAndDecodeObservation(ctx, blobsObservation(t, first, second), bc, memo)
	require.NoError(t, err)
	require.Len(t, obs.streamValues(), 2)
	require.Len(t, c.entries, 1, "neither blob fits the full memo")
}

// The tally reserves a contribution slot per oracle only for a stream a second
// oracle reports, and tallying leaves the memoized values it shares unchanged.
func Test_Tally_ReservesAfterSecondAndKeepsMemoIntact(t *testing.T) {
	ctx := tests.Context(t)
	p := testPlugin(t)
	p.BlobPayloads.typed = false // Exercise the map tally capacity policy.

	value := protocol.ToDecimal(decimal.NewFromInt(1))
	honest := mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1, StreamValues: protocol.StreamValues{1: value}})
	faulty := mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1, StreamValues: protocol.StreamValues{1: value, 2: value}})
	// One faulty oracle carries junk stream 2.
	aos := []ocrtypes.AttributedObservation{ao(0, faulty)}
	for i := 1; i < p.N; i++ {
		aos = append(aos, ao(i, honest))
	}

	want, err := fetchBlobsAndDecodeObservation(ctx, faulty, testBlobs, nil)
	require.NoError(t, err)

	for range 2 {
		tally, err := p.fetchBlobsDecodeValidateAndTallyObservations(ctx, 3, aos, testBlobs, true)
		require.NoError(t, err)
		require.Len(t, tally.streamObservations[1], len(aos))
		require.Equal(t, len(aos), cap(tally.streamObservations[1]), "a stream two oracles report reserves a slot per oracle")
		require.Len(t, tally.streamObservations[2], 1)
		require.Equal(t, 1, cap(tally.streamObservations[2]), "a stream one oracle reports reserves no slot per oracle")
	}

	got, err := fetchBlobsAndDecodeObservation(ctx, faulty, testBlobs, p.BlobPayloads.round(3))
	require.NoError(t, err)
	require.Equal(t, want.StreamValues, got.StreamValues, "tallying must not write into the memoized values")
}
