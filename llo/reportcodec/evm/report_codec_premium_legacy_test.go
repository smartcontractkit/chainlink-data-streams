package evm

import (
	"fmt"
	"math"
	"math/big"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2/types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
	v3 "github.com/smartcontractkit/chainlink-data-streams/llo/reportcodec/evm/v3"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

func FuzzReportCodecPremiumLegacy_Decode(f *testing.F) {
	f.Add([]byte("not a protobuf"))
	f.Add([]byte{0x0a, 0x00})             // empty protobuf
	f.Add([]byte{0x0a, 0x02, 0x08, 0x01}) // invalid protobuf
	f.Add(([]byte)(nil))
	f.Add([]byte{})

	validReport := newValidPremiumLegacyReport()
	feedID := [32]uint8{0x1, 0x2, 0x3, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0}
	cd := llotypes.ChannelDefinition{Opts: llotypes.ChannelOpts(fmt.Sprintf(`{"baseUSDFee":"10.50","expirationWindow":60,"feedId":"0x%x","multiplier":10}`, feedID))}

	codec := ReportCodecPremiumLegacy{logger.Test(f), 100002}
	cache := protocol.NewOptsCache()
	cache.Set(validReport.ChannelID, cd.Opts)

	validEncodedReport, err := codec.Encode(validReport, cd, cache)
	require.NoError(f, err)
	f.Add(validEncodedReport)

	f.Fuzz(func(t *testing.T, data []byte) {
		codec.Decode(data) //nolint:errcheck // test // test that it doesn't panic, don't care about errors
	})
}

func newValidPremiumLegacyReport() protocol.Report {
	return protocol.Report{
		ConfigDigest:                    types.ConfigDigest{1, 2, 3},
		SeqNr:                           32,
		ChannelID:                       llotypes.ChannelID(31),
		ValidAfterNanoseconds:           28 * 1e9,
		ObservationTimestampNanoseconds: 34 * 1e9,
		Values:                          []protocol.StreamValue{protocol.ToDecimal(decimal.NewFromInt(35)), protocol.ToDecimal(decimal.NewFromInt(36)), &protocol.Quote{Bid: decimal.NewFromInt(37), Benchmark: decimal.NewFromInt(38), Ask: decimal.NewFromInt(39)}},
		Specimen:                        false,
	}
}

func Test_ReportCodecPremiumLegacy(t *testing.T) {
	rc := ReportCodecPremiumLegacy{logger.Test(t), 2}

	feedID := [32]uint8{0x1, 0x2, 0x3, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0}
	cd := llotypes.ChannelDefinition{Opts: llotypes.ChannelOpts(fmt.Sprintf(`{"baseUSDFee":"10.50","expirationWindow":60,"feedId":"0x%x","multiplier":10}`, feedID))}

	t.Run("Encode errors if no values", func(t *testing.T) {
		cache := protocol.NewOptsCache()
		cache.Set(0, cd.Opts)
		_, err := rc.Encode(protocol.Report{}, cd, cache)
		require.Error(t, err)

		assert.Contains(t, err.Error(), "ReportCodecPremiumLegacy cannot encode; got unusable report; ReportCodecPremiumLegacy requires exactly 3 values (NativePrice, LinkPrice, Quote{Bid, Mid, Ask}); got report.Values: []")
	})

	t.Run("does not encode specimen reports", func(t *testing.T) {
		report := newValidPremiumLegacyReport()
		report.Specimen = true
		cache := protocol.NewOptsCache()
		cache.Set(report.ChannelID, cd.Opts)

		_, err := rc.Encode(report, cd, cache)
		require.Error(t, err)
		require.EqualError(t, err, "ReportCodecPremiumLegacy does not support encoding specimen reports")
	})

	t.Run("Encode constructs a report from observations", func(t *testing.T) {
		report := newValidPremiumLegacyReport()
		cache := protocol.NewOptsCache()
		cache.Set(report.ChannelID, cd.Opts)

		encoded, err := rc.Encode(report, cd, cache)
		require.NoError(t, err)

		assert.Len(t, encoded, 288)
		assert.Equal(t, []byte{0x1, 0x2, 0x3, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x1d, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x22, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x4, 0x29, 0xd0, 0x69, 0x18, 0x9e, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x4, 0xc, 0x35, 0x49, 0xbb, 0x7d, 0x2a, 0xab, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x5e, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x1, 0x7c, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x1, 0x72, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x1, 0x86}, encoded)

		decoded, err := v3.Decode(encoded)
		require.NoError(t, err)
		assert.Equal(t, feedID, decoded.FeedId)
		assert.Equal(t, uint32(34), decoded.ObservationsTimestamp)
		assert.Equal(t, big.NewInt(380), decoded.BenchmarkPrice)
		assert.Equal(t, big.NewInt(370), decoded.Bid)
		assert.Equal(t, big.NewInt(390), decoded.Ask)
		assert.Equal(t, uint32(29), decoded.ValidFromTimestamp)
		assert.Equal(t, uint32(94), decoded.ExpiresAt)
		assert.Equal(t, big.NewInt(291666666666666667), decoded.LinkFee)
		assert.Equal(t, big.NewInt(300000000000000000), decoded.NativeFee)

		t.Run("Decode decodes the report", func(t *testing.T) {
			decoded, err := rc.Decode(encoded)
			require.NoError(t, err)

			assert.Equal(t, &v3.Report{
				FeedId:                [32]uint8{0x1, 0x2, 0x3, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0},
				ObservationsTimestamp: 0x22,
				BenchmarkPrice:        big.NewInt(380),
				Bid:                   big.NewInt(370),
				Ask:                   big.NewInt(390),
				ValidFromTimestamp:    0x1d,
				ExpiresAt:             uint32(94),
				LinkFee:               big.NewInt(291666666666666667),
				NativeFee:             big.NewInt(300000000000000000),
			}, decoded)
		})
	})

	t.Run("uses zero values if fees are missing", func(t *testing.T) {
		report := protocol.Report{
			Values: []protocol.StreamValue{nil, nil, &protocol.Quote{Bid: decimal.NewFromInt(37), Benchmark: decimal.NewFromInt(38), Ask: decimal.NewFromInt(39)}},
		}
		cache := protocol.NewOptsCache()
		cache.Set(report.ChannelID, cd.Opts)

		encoded, err := rc.Encode(report, cd, cache)
		require.NoError(t, err)

		assert.Len(t, encoded, 288)
		assert.Equal(t, []byte{0x1, 0x2, 0x3, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x1, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x3c, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x1, 0x7c, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x1, 0x72, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x1, 0x86}, encoded)

		decoded, err := rc.Decode(encoded)
		require.NoError(t, err)

		assert.Equal(t, feedID, decoded.FeedId)
		assert.Equal(t, uint32(0), decoded.ObservationsTimestamp)
		assert.Equal(t, big.NewInt(380).String(), decoded.BenchmarkPrice.String())
		assert.Equal(t, big.NewInt(370).String(), decoded.Bid.String())
		assert.Equal(t, big.NewInt(390).String(), decoded.Ask.String())
		assert.Equal(t, uint32(1), decoded.ValidFromTimestamp)
		assert.Equal(t, uint32(60), decoded.ExpiresAt)
		assert.Equal(t, big.NewInt(0).String(), decoded.LinkFee.String())
		assert.Equal(t, big.NewInt(0).String(), decoded.NativeFee.String())
	})

	t.Run("Decode errors on invalid report", func(t *testing.T) {
		_, err := rc.Decode([]byte{1, 2, 3})
		require.EqualError(t, err, "failed to decode report: abi: cannot marshal in to go type: length insufficient 3 require 32")

		longBad := make([]byte, 64)
		for i := 0; i < len(longBad); i++ {
			longBad[i] = byte(i)
		}
		_, err = rc.Decode(longBad)
		require.EqualError(t, err, "failed to decode report: abi: improperly encoded uint32 value")
	})
}

type UnhandledStreamValue struct{}

var _ protocol.StreamValue = &UnhandledStreamValue{}

func (sv *UnhandledStreamValue) MarshalBinary() (data []byte, err error) { return }
func (sv *UnhandledStreamValue) UnmarshalBinary(data []byte) error       { return nil }
func (sv *UnhandledStreamValue) MarshalText() (text []byte, err error)   { return }
func (sv *UnhandledStreamValue) UnmarshalText(text []byte) error         { return nil }
func (sv *UnhandledStreamValue) Type() protocol.LLOStreamValue_Type      { return 0 }

func Test_ExtractReportValues(t *testing.T) {
	t.Run("with wrong number of stream values", func(t *testing.T) {
		report := protocol.Report{Values: []protocol.StreamValue{protocol.ToDecimal(decimal.NewFromInt(35)), protocol.ToDecimal(decimal.NewFromInt(36))}}
		_, _, _, err := ExtractReportValues(report)
		require.EqualError(t, err, "ReportCodecPremiumLegacy requires exactly 3 values (NativePrice, LinkPrice, Quote{Bid, Mid, Ask}); got report.Values: [35 36]")
	})
	t.Run("with (nil, nil, nil) values", func(t *testing.T) {
		report := protocol.Report{Values: []protocol.StreamValue{nil, nil, nil}}
		_, _, _, err := ExtractReportValues(report)

		require.EqualError(t, err, "ReportCodecPremiumLegacy expects third stream value to be of type *Quote; got: <nil>")
	})
	t.Run("with ((*protocol.Quote)(nil), nil, (*protocol.Quote)(nil)) values", func(t *testing.T) {
		report := protocol.Report{Values: []protocol.StreamValue{(*protocol.Quote)(nil), nil, (*protocol.Quote)(nil)}}
		nativePrice, linkPrice, quote, err := ExtractReportValues(report)

		require.EqualError(t, err, "ReportCodecPremiumLegacy expects third stream value to be non-nil")
		assert.Equal(t, decimal.Zero, nativePrice)
		assert.Equal(t, decimal.Zero, linkPrice)
		assert.Nil(t, quote)
	})
	t.Run("with (*protocol.Decimal, *protocol.Decimal, *protocol.Decimal) values", func(t *testing.T) {
		report := protocol.Report{Values: []protocol.StreamValue{protocol.ToDecimal(decimal.NewFromInt(35)), protocol.ToDecimal(decimal.NewFromInt(36)), protocol.ToDecimal(decimal.NewFromInt(37))}}
		_, _, _, err := ExtractReportValues(report)

		require.EqualError(t, err, "ReportCodecPremiumLegacy expects third stream value to be of type *Quote; got: *protocol.Decimal")
	})
	t.Run("with ((*protocol.Quote)(nil), nil, *protocol.Quote) values", func(t *testing.T) {
		report := protocol.Report{Values: []protocol.StreamValue{(*protocol.Quote)(nil), nil, &protocol.Quote{Bid: decimal.NewFromInt(37), Benchmark: decimal.NewFromInt(38), Ask: decimal.NewFromInt(39)}}}
		nativePrice, linkPrice, quote, err := ExtractReportValues(report)

		require.NoError(t, err)
		assert.Equal(t, decimal.Zero, nativePrice)
		assert.Equal(t, decimal.Zero, linkPrice)
		assert.Equal(t, &protocol.Quote{Bid: decimal.NewFromInt(37), Benchmark: decimal.NewFromInt(38), Ask: decimal.NewFromInt(39)}, quote)
	})
	t.Run("with unrecognized types", func(t *testing.T) {
		report := protocol.Report{Values: []protocol.StreamValue{&UnhandledStreamValue{}, &UnhandledStreamValue{}, &UnhandledStreamValue{}}}
		_, _, _, err := ExtractReportValues(report)

		require.EqualError(t, err, "ReportCodecPremiumLegacy failed to extract native price: expected *Decimal or *Quote; got: *evm.UnhandledStreamValue")

		report = protocol.Report{Values: []protocol.StreamValue{protocol.ToDecimal(decimal.NewFromInt(35)), &UnhandledStreamValue{}, &UnhandledStreamValue{}}}
		_, _, _, err = ExtractReportValues(report)

		require.EqualError(t, err, "ReportCodecPremiumLegacy failed to extract link price: expected *Decimal or *Quote; got: *evm.UnhandledStreamValue")

		report = protocol.Report{Values: []protocol.StreamValue{protocol.ToDecimal(decimal.NewFromInt(35)), protocol.ToDecimal(decimal.NewFromInt(36)), &UnhandledStreamValue{}}}
		_, _, _, err = ExtractReportValues(report)

		require.EqualError(t, err, "ReportCodecPremiumLegacy expects third stream value to be of type *Quote; got: *evm.UnhandledStreamValue")
	})
	t.Run("with (*protocol.Decimal, *protocol.Decimal, *protocol.Quote) values", func(t *testing.T) {
		report := protocol.Report{Values: []protocol.StreamValue{protocol.ToDecimal(decimal.NewFromInt(35)), protocol.ToDecimal(decimal.NewFromInt(36)), &protocol.Quote{Bid: decimal.NewFromInt(37), Benchmark: decimal.NewFromInt(38), Ask: decimal.NewFromInt(39)}}}
		nativePrice, linkPrice, quote, err := ExtractReportValues(report)

		require.NoError(t, err)
		assert.Equal(t, decimal.NewFromInt(35), nativePrice)
		assert.Equal(t, decimal.NewFromInt(36), linkPrice)
		assert.Equal(t, &protocol.Quote{Bid: decimal.NewFromInt(37), Benchmark: decimal.NewFromInt(38), Ask: decimal.NewFromInt(39)}, quote)
	})
	t.Run("with (*protocol.Quote, *protocol.Quote, *protocol.Quote) values", func(t *testing.T) {
		report := protocol.Report{Values: []protocol.StreamValue{&protocol.Quote{Bid: decimal.NewFromInt(35), Benchmark: decimal.NewFromInt(36), Ask: decimal.NewFromInt(37)}, &protocol.Quote{Bid: decimal.NewFromInt(38), Benchmark: decimal.NewFromInt(39), Ask: decimal.NewFromInt(40)}, &protocol.Quote{Bid: decimal.NewFromInt(41), Benchmark: decimal.NewFromInt(42), Ask: decimal.NewFromInt(43)}}}
		nativePrice, linkPrice, quote, err := ExtractReportValues(report)

		require.NoError(t, err)
		assert.Equal(t, decimal.NewFromInt(36), nativePrice)
		assert.Equal(t, decimal.NewFromInt(39), linkPrice)
		assert.Equal(t, &protocol.Quote{Bid: decimal.NewFromInt(41), Benchmark: decimal.NewFromInt(42), Ask: decimal.NewFromInt(43)}, quote)
	})
	t.Run("with (nil, nil, *protocol.Quote) values", func(t *testing.T) {
		report := protocol.Report{Values: []protocol.StreamValue{nil, nil, &protocol.Quote{Bid: decimal.NewFromInt(37), Benchmark: decimal.NewFromInt(38), Ask: decimal.NewFromInt(39)}}}
		nativePrice, linkPrice, quote, err := ExtractReportValues(report)

		require.NoError(t, err)
		assert.Equal(t, decimal.Zero, nativePrice)
		assert.Equal(t, decimal.Zero, linkPrice)
		assert.Equal(t, &protocol.Quote{Bid: decimal.NewFromInt(37), Benchmark: decimal.NewFromInt(38), Ask: decimal.NewFromInt(39)}, quote)
	})
}

func Test_LLOExtraHash(t *testing.T) {
	donID := uint32(8)
	extraHash := LLOExtraHash(donID)
	assert.Equal(t, "0x0000000000000000000000000000000000000000000000000000000800000001", extraHash.String())
}

func Test_ReportCodecPremiumLegacy_Verify(t *testing.T) {
	c := ReportCodecPremiumLegacy{}
	t.Run("unrecognized fields in opts", func(t *testing.T) {
		cd := llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked,
			Opts:         []byte(`{"unknown":"field"}`),
		}
		err := c.Verify(cd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown field")
	})
	t.Run("invalid opts", func(t *testing.T) {
		cd := llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked,
			Opts:         []byte(`"invalid"`),
		}
		err := c.Verify(cd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid Opts, got: \"\\\"invalid\\\"\"")
	})
	t.Run("negative BaseUSDFee", func(t *testing.T) {
		cd := llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked,
			Opts:         []byte(`{"baseUSDFee":"-1"}`),
		}
		err := c.Verify(cd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "baseUSDFee must be non-negative")
	})
	t.Run("BaseUSDFee out of bounds", func(t *testing.T) {
		for fee, want := range map[string]string{
			"1e41":     "baseUSDFee exponent must be within ±40; got: 41",
			"1e-41":    "baseUSDFee exponent must be within ±40; got: -41",
			"1e400000": "baseUSDFee exponent must be within ±40; got: 400000",
			"6277101735386680763835789423207666416102355444464034512896": "baseUSDFee coefficient must be at most 192 bits; got: 193",
		} {
			cd := llotypes.ChannelDefinition{
				ReportFormat: llotypes.ReportFormatEVMPremiumLegacy,
				Opts:         []byte(`{"baseUSDFee":"` + fee + `"}`),
			}
			require.EqualError(t, c.Verify(cd), want, fee)
		}
	})
	t.Run("zero feedID", func(t *testing.T) {
		cd := llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked,
			Opts:         []byte(`{"feedID":"0x"}`),
		}
		err := c.Verify(cd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid Opts, got: \"{\\\"feedID\\\":\\\"0x\\\"}\"; hex string has length 0, want 64 for common.Hash")
	})
	t.Run("incorrect number of streams", func(t *testing.T) {
		cd := llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked,
			Opts:         []byte(`{"baseUSDFee":"1","feedID":"0x1111111111111111111111111111111111111111111111111111111111111111"}`),
		}
		err := c.Verify(cd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ReportFormatEVMPremiumLegacy requires exactly 3 streams (NativePrice, LinkPrice, Quote); got: []")
	})
	t.Run("invalid feedID", func(t *testing.T) {
		cd := llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked,
			Opts:         []byte(`{"baseUSDFee":"1","feedID":"foo"}`),
		}
		err := c.Verify(cd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "json: cannot unmarshal hex string without 0x prefix into Go value of type common.Hash")
	})
	t.Run("valid", func(t *testing.T) {
		cd := llotypes.ChannelDefinition{
			Streams: []llotypes.Stream{
				{
					StreamID:   1,
					Aggregator: llotypes.AggregatorMedian,
				},
				{
					StreamID:   2,
					Aggregator: llotypes.AggregatorMedian,
				},
				{
					StreamID:   3,
					Aggregator: llotypes.AggregatorMedian,
				},
			},
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked,
			Opts:         []byte(`{"baseUSDFee":"1","feedID":"0x1111111111111111111111111111111111111111111111111111111111111111"}`),
		}
		err := c.Verify(cd)
		require.NoError(t, err)
	})
}

func Test_ReportCodecPremiumLegacy_Encode_TimestampOverflow(t *testing.T) {
	rc := ReportCodecPremiumLegacy{logger.Test(t), 2}
	feedID := [32]uint8{0x1, 0x2, 0x3}

	t.Run("rejects expiresAt that would overflow uint32", func(t *testing.T) {
		cd := llotypes.ChannelDefinition{Opts: llotypes.ChannelOpts(fmt.Sprintf(`{"baseUSDFee":"10.50","expirationWindow":%d,"feedId":"0x%x","multiplier":10}`, math.MaxUint32, feedID))}
		report := newValidPremiumLegacyReport()
		cache := protocol.NewOptsCache()
		cache.Set(report.ChannelID, cd.Opts)

		_, err := rc.Encode(report, cd, cache)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expiresAt exceeds uint32 range")
	})

	t.Run("rejects validFromTimestamp that would overflow uint32", func(t *testing.T) {
		cd := llotypes.ChannelDefinition{Opts: llotypes.ChannelOpts(fmt.Sprintf(`{"baseUSDFee":"10.50","expirationWindow":0,"feedId":"0x%x","multiplier":10}`, feedID))}
		report := newValidPremiumLegacyReport()
		report.ValidAfterNanoseconds = uint64(math.MaxUint32) * 1e9
		report.ObservationTimestampNanoseconds = uint64(math.MaxUint32) * 1e9
		cache := protocol.NewOptsCache()
		cache.Set(report.ChannelID, cd.Opts)

		_, err := rc.Encode(report, cd, cache)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "validFromTimestamp 4294967296 exceeds uint32 range")
	})
}

func Test_ReportCodecPremiumLegacy_Pack_TooManySignatures(t *testing.T) {
	rc := ReportCodecPremiumLegacy{logger.Test(t), 2}

	sigs := make([]ocrtypes.AttributedOnchainSignature, 33)
	_, err := rc.Pack(ocrtypes.ConfigDigest{1, 2, 3}, 42, []byte("report"), sigs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too many signatures; max: 32, got: 33")
}
