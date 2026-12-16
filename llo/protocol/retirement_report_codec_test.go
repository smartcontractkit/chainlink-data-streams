package protocol

import (
	"encoding/hex"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

func Test_StandardRetirementReportCodec(t *testing.T) {
	codec := StandardRetirementReportCodec{}

	t.Run("encodes/decodes with ValidAfterNanoseconds", func(t *testing.T) {
		rr := RetirementReport{
			ProtocolVersion: 1,
			ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{
				1: uint64(2 * time.Second),
				2: uint64(3 * time.Second),
				3: uint64(100 * time.Millisecond),
			},
		}

		encoded, err := codec.Encode(rr)
		require.NoError(t, err)

		assert.Equal(t, `{"ProtocolVersion":1,"ValidAfterNanoseconds":{"1":2000000000,"2":3000000000,"3":100000000}}`, string(encoded)) //nolint:testifylint // need to verify exact match including order for determinism

		decoded, err := codec.Decode(encoded)
		require.NoError(t, err)

		require.Equal(t, rr, decoded)
	})

	reportWithChannels := func(n int) []byte {
		rr := RetirementReport{ProtocolVersion: 1, ValidAfterNanoseconds: make(map[llotypes.ChannelID]uint64, n)}
		for i := range n {
			rr.ValidAfterNanoseconds[llotypes.ChannelID(i)] = uint64(i)
		}
		encoded, err := codec.Encode(rr)
		require.NoError(t, err)
		return encoded
	}

	t.Run("decodes a report at MaxRetirementReportChannels", func(t *testing.T) {
		decoded, err := codec.Decode(reportWithChannels(MaxRetirementReportChannels))
		require.NoError(t, err)
		assert.Len(t, decoded.ValidAfterNanoseconds, MaxRetirementReportChannels)
	})

	t.Run("rejects a report over MaxRetirementReportChannels", func(t *testing.T) {
		_, err := codec.Decode(reportWithChannels(MaxRetirementReportChannels + 1))
		require.ErrorContains(t, err, fmt.Sprintf("retirement report has %d channels, max %d", MaxRetirementReportChannels+1, MaxRetirementReportChannels))
	})
}

func Test_CompactRetirementReportCodec(t *testing.T) {
	codec := CompactRetirementReportCodec{}
	rr := RetirementReport{
		ProtocolVersion: 1,
		ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{
			1:              uint64(2 * time.Second),
			2:              uint64(3 * time.Second),
			3:              uint64(100 * time.Millisecond),
			math.MaxUint32: math.MaxUint64,
		},
		HistoryBackfill: map[llotypes.ChannelID]llotypes.ChannelID{2: 1, math.MaxUint32: 3},
	}

	encoded, err := codec.Encode(rr)
	require.NoError(t, err)
	assert.Equal(t, "0108011208010101fcffffff0f1a1380d0acf30e80a8d6b907fff3d3cd158184af5f220201022a020103", hex.EncodeToString(encoded))
	for _, c := range []RetirementReportCodec{codec, StandardRetirementReportCodec{}} {
		decoded, err := c.Decode(encoded)
		require.NoError(t, err)
		require.Equal(t, rr, decoded)
	}

	t.Run("reads JSON, which does not say which channels were backfills", func(t *testing.T) {
		js, err := StandardRetirementReportCodec{}.Encode(rr)
		require.NoError(t, err)
		require.NotContains(t, string(js), "HistoryBackfill")
		decoded, err := codec.Decode(js)
		require.NoError(t, err)
		require.Nil(t, decoded.HistoryBackfill)
		require.Equal(t, rr.ValidAfterNanoseconds, decoded.ValidAfterNanoseconds)
	})

	t.Run("no channels", func(t *testing.T) {
		encoded, err := codec.Encode(RetirementReport{ProtocolVersion: 7})
		require.NoError(t, err)
		decoded, err := codec.Decode(encoded)
		require.NoError(t, err)
		assert.Equal(t, uint32(7), decoded.ProtocolVersion)
		assert.Empty(t, decoded.ValidAfterNanoseconds)
		assert.NotNil(t, decoded.HistoryBackfill)
		assert.Empty(t, decoded.HistoryBackfill)
	})

	t.Run("backfill without a watermark", func(t *testing.T) {
		_, err := codec.Encode(RetirementReport{ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{1: 1}, HistoryBackfill: map[llotypes.ChannelID]llotypes.ChannelID{2: 1}})
		require.Error(t, err)
	})

	t.Run("channel cap", func(t *testing.T) {
		rr := RetirementReport{ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{}}
		for i := range MaxRetirementReportChannels + 1 {
			rr.ValidAfterNanoseconds[llotypes.ChannelID(i)] = uint64(i)
		}
		over, err := codec.Encode(rr)
		require.NoError(t, err)
		_, err = codec.Decode(over)
		require.ErrorContains(t, err, fmt.Sprintf("retirement report has %d channels, max %d", MaxRetirementReportChannels+1, MaxRetirementReportChannels))

		delete(rr.ValidAfterNanoseconds, 0)
		at, err := codec.Encode(rr)
		require.NoError(t, err)
		decoded, err := codec.Decode(at)
		require.NoError(t, err)
		assert.Len(t, decoded.ValidAfterNanoseconds, MaxRetirementReportChannels)
	})

	marshal := func(pb *LLORetirementReportProto) []byte {
		b, err := proto.Marshal(pb)
		require.NoError(t, err)
		return append([]byte{compactRetirementReportVersion}, b...)
	}
	for name, b := range map[string][]byte{
		"not protobuf":            {compactRetirementReportVersion, 0xff},
		"missing watermark":       marshal(&LLORetirementReportProto{ChannelIDGaps: []uint32{1, 1}, ValidAfterDeltas: []int64{1}}),
		"repeated channel":        marshal(&LLORetirementReportProto{ChannelIDGaps: []uint32{1, 0}, ValidAfterDeltas: []int64{1, 1}}),
		"channel ID out of range": marshal(&LLORetirementReportProto{ChannelIDGaps: []uint32{math.MaxUint32, 1}, ValidAfterDeltas: []int64{1, 1}}),
		"repeated backfill":       marshal(&LLORetirementReportProto{ChannelIDGaps: []uint32{1, 1}, ValidAfterDeltas: []int64{1, 1}, HistoryBackfillIndexGaps: []uint32{0, 0}}),
		"backfill out of range":   marshal(&LLORetirementReportProto{ChannelIDGaps: []uint32{1, 1}, ValidAfterDeltas: []int64{1, 1}, HistoryBackfillIndexGaps: []uint32{2}}),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := codec.Decode(b)
			require.Error(t, err)
		})
	}
}

// FuzzCompactRetirementReportDecode requires every compact report that
// decodes to encode to a report that decodes the same. JSON is left out:
// goccy/go-json panics on some malformed input, and retirement reports are
// decoded only once their signatures check out.
func FuzzCompactRetirementReportDecode(f *testing.F) {
	f.Add([]byte{0x08, 0x01, 0x12, 0x02, 0x01, 0x01, 0x1a, 0x02, 0x02, 0x02, 0x22, 0x01, 0x01})
	f.Add([]byte{0x12, 0x01, 0x05, 0x1a, 0x01, 0x03})
	f.Fuzz(func(t *testing.T, body []byte) {
		rr, err := DecodeRetirementReport(append([]byte{compactRetirementReportVersion}, body...))
		if err != nil {
			return
		}
		encoded, err := CompactRetirementReportCodec{}.Encode(rr)
		require.NoError(t, err)
		again, err := DecodeRetirementReport(encoded)
		require.NoError(t, err)
		require.True(t, rr.SameContents(again))
	})
}
