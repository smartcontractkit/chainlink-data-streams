package llo

import (
	"math/big"
	"slices"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// The typed decoder must accept exactly what the map decoder accepts, with the
// same errors and values.
func FuzzTypedBlobDecodeMatches(f *testing.F) {
	for _, sv := range []protocol.StreamValues{
		{1: protocol.ToDecimal(decimal.New(5, -2)), 4: protocol.ToDecimal(decimal.New(-1<<40, 3)), 9: protocol.ToDecimal(decimal.New(0, 0))},
		{2: &protocol.Quote{Bid: decimal.New(1, 0), Benchmark: decimal.New(2, 0), Ask: decimal.New(3, 0)}, 3: protocol.ToDecimal(decimal.New(7, 1))},
		{2: &protocol.TimestampedStreamValue{ObservedAtNanoseconds: 9, StreamValue: protocol.ToDecimal(decimal.New(1, 0))}, 5: protocol.ToDecimal(decimal.NewFromBigInt(new(big.Int).Lsh(big.NewInt(1), 70), 0))},
	} {
		b, err := encodeColumnarBlobPayload(sv, 3, 4)
		require.NoError(f, err)
		f.Add(b[1:])
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		plain, perr := decodeColumnarBlobPayload(body, maxDecompressedBlobPayloadBytes)
		typed, terr := decodeColumnarBlobPayloadAs(body, maxDecompressedBlobPayloadBytes, true)
		require.Equal(t, perr == nil, terr == nil, "%v vs %v", perr, terr)
		if perr != nil {
			require.Equal(t, perr.Error(), terr.Error())
			return
		}
		require.Equal(t, plain.values, typed.streamValues())
		require.Equal(t, plain.size, typed.size)
		require.Equal(t, plain.cycleStartSeqNr, typed.cycleStartSeqNr)
		require.Equal(t, plain.observedTimestampNanos, typed.observedTimestampNanos)
		if typed.cols != nil {
			for i := 1; i < len(typed.cols.ids); i++ {
				require.Less(t, typed.cols.ids[i-1], typed.cols.ids[i])
			}
			for id := range typed.cols.rest {
				_, dup := slices.BinarySearch(typed.cols.ids, id)
				require.False(t, dup)
			}
		}
	})
}
