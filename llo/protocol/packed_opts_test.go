package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

const evmABIOptsJSON = `{"baseUSDFee":"0.32","expirationWindow":2592000,"feedID":"0x0003f4b3c5ae8a2cdd1b3bd0d6bc6d6b1a3a5e6d2c6b4b5a1e2d3c4b5a6978f1","abi":[{"type":"int192","multiplier":"1000000000000000000"}]}`

func TestPackOpts_EVMABI(t *testing.T) {
	var format llotypes.ReportFormat = llotypes.ReportFormatEVMABIEncodeUnpacked
	for _, opts := range []string{
		evmABIOptsJSON,
		// Key order, spacing and number forms do not matter.
		`{ "abi": [ {"multiplier": "0xde0b6b3a7640000", "type": "int192"} ], "feedID": "0x0003F4B3C5AE8A2CDD1B3BD0D6BC6D6B1A3A5E6D2C6B4B5A1E2D3C4B5A6978F1", "expirationWindow": 2592000, "baseUSDFee": "0.320" }`,
		`{"baseUSDFee":"1","expirationWindow":0,"feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[{"type":"int192","multiplier":null},{"type":"bool","expression":"Sum(s1)","expressionStreamId":7}],"TimeResolution":"ms","maxReportRange":"10m0s"}`,
		// A multiplier that is not a power of ten, and a zero one.
		`{"baseUSDFee":"2","expirationWindow":1,"feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[{"type":"int192","multiplier":"1234"},{"type":"int192","multiplier":"0"},{"type":"int192","multiplier":"1"}]}`,
		`{"baseUSDFee":"0","expirationWindow":1,"feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[]}`,
	} {
		packed, ok := PackOpts(format, []byte(opts))
		require.True(t, ok, opts)
		canonical, err := UnpackOpts(format, packed)
		require.NoError(t, err)
		repacked, ok := PackOpts(format, canonical)
		require.True(t, ok)
		assert.Equal(t, packed, repacked, "canonical JSON packs to the same bytes")
		assert.Equal(t, canonical, CanonicalOpts(format, canonical), "canonical JSON is a fixed point")
		got, ok := PackCanonicalOpts(format, canonical)
		assert.True(t, ok)
		assert.Equal(t, packed, got)
		if _, ok := PackCanonicalOpts(format, []byte(opts)); ok {
			assert.Equal(t, canonical, []byte(opts), "only canonical opts pack through PackCanonicalOpts")
		}

		var before, after evmABIOpts
		require.NoError(t, decodeStrict([]byte(opts), &before))
		require.NoError(t, decodeStrict(canonical, &after))
		assert.True(t, before.BaseUSDFee.Equal(after.BaseUSDFee))
		before.BaseUSDFee = after.BaseUSDFee
		assert.Equal(t, before, after, "canonical JSON decodes to the same values")
		assert.Less(t, len(packed), len(opts))
	}
	packed, _ := PackOpts(format, []byte(evmABIOptsJSON))
	t.Logf("%d bytes of JSON pack into %d", len(evmABIOptsJSON), len(packed))
}

func TestPackOpts_LeavesOtherOptsAsJSON(t *testing.T) {
	for name, tc := range map[string]struct {
		format llotypes.ReportFormat
		opts   string
	}{
		"format without a packer":   {llotypes.ReportFormatJSON, `{"foo":"bar"}`},
		"unknown field":             {llotypes.ReportFormatEVMABIEncodeUnpacked, `{"baseUSDFee":"1","feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[],"newField":1}`},
		"unknown ABI field":         {llotypes.ReportFormatEVMABIEncodeUnpacked, `{"baseUSDFee":"1","feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[{"type":"int192","streamID":3}]}`},
		"nested ABI encoders":       {llotypes.ReportFormatEVMABIEncodeUnpacked, `{"baseUSDFee":"1","feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[[{"type":"int192"},{"type":"int192"}]]}`},
		"negative multiplier":       {llotypes.ReportFormatEVMABIEncodeUnpacked, `{"baseUSDFee":"1","feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[{"type":"int192","multiplier":"-10"}]}`},
		"trailing data":             {llotypes.ReportFormatEVMABIEncodeUnpacked, evmABIOptsJSON + `{}`},
		"trailing bracket":          {llotypes.ReportFormatEVMABIEncodeUnpacked, evmABIOptsJSON + `}`},
		"not JSON":                  {llotypes.ReportFormatEVMABIEncodeUnpacked, `nope`},
		"empty":                     {llotypes.ReportFormatEVMABIEncodeUnpacked, ``},
		"fee with a large exponent": {llotypes.ReportFormatEVMABIEncodeUnpacked, `{"baseUSDFee":"1e20000","feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[]}`},
		"fee with a huge exponent":  {llotypes.ReportFormatEVMABIEncodeUnpacked, `{"baseUSDFee":"1e999999999","feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[]}`},
		"fee with a tiny exponent":  {llotypes.ReportFormatEVMABIEncodeUnpacked, `{"baseUSDFee":"1e-999999999","feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[]}`},
		"multiplier over 256 bits":  {llotypes.ReportFormatEVMABIEncodeUnpacked, `{"baseUSDFee":"1","feedID":"0x0000000000000000000000000000000000000000000000000000000000000001","abi":[{"type":"int256","multiplier":"115792089237316195423570985008687907853269984665640564039457584007913129639937"}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			_, ok := PackOpts(tc.format, []byte(tc.opts))
			require.False(t, ok)
			require.Equal(t, []byte(tc.opts), CanonicalOpts(tc.format, []byte(tc.opts)))
			require.Equal(t, len(tc.opts), StoredOptsSize(tc.format, []byte(tc.opts)))
		})
	}
}

func TestUnpackOpts_RejectsMalformed(t *testing.T) {
	var format llotypes.ReportFormat = llotypes.ReportFormatEVMABIEncodeUnpacked
	packed, ok := PackOpts(format, []byte(evmABIOptsJSON))
	require.True(t, ok)
	_, err := UnpackOpts(llotypes.ReportFormatJSON, packed)
	require.Error(t, err)
	_, err = UnpackOpts(format, packed[:len(packed)-1])
	require.Error(t, err)

	var pb LLOEVMABIOptsProto
	require.NoError(t, proto.Unmarshal(packed, &pb))
	marshal := func(edit func(*LLOEVMABIOptsProto)) []byte {
		c := proto.Clone(&pb).(*LLOEVMABIOptsProto)
		edit(c)
		b, err := proto.Marshal(c)
		require.NoError(t, err)
		return b
	}
	for name, tc := range map[string]struct {
		edit func(*LLOEVMABIOptsProto)
		err  string
	}{
		"short feed ID":   {func(o *LLOEVMABIOptsProto) { o.FeedID = o.FeedID[1:] }, "feed ID"},
		"time resolution": {func(o *LLOEVMABIOptsProto) { o.TimeResolution = uint32(ResolutionNanoseconds) + 1 }, "time resolution"},
		"report range":    {func(o *LLOEVMABIOptsProto) { o.MaxReportRangeNanoseconds = 1 << 63 }, "report range"},
		"fee":             {func(o *LLOEVMABIOptsProto) { o.BaseUSDFee = "one" }, "fee"},
		"multiplier power": {func(o *LLOEVMABIOptsProto) {
			o.Abi[0].Multiplier = &LLOEVMABIEntryProto_MultiplierPow10{maxMultiplierPow10 + 1}
		}, "out of range"},
		// Each of these unpacks to the same JSON as the original, which
		// packs back to other bytes.
		"multiplier as bytes": {func(o *LLOEVMABIOptsProto) {
			o.Abi[0].Multiplier = &LLOEVMABIEntryProto_MultiplierBytes{big.NewInt(1_000_000_000_000_000_000).Bytes()}
		}, "not in canonical form"},
		"fee written otherwise": {func(o *LLOEVMABIOptsProto) { o.BaseUSDFee = "0.320" }, "not in canonical form"},
		"unknown field": {func(o *LLOEVMABIOptsProto) {
			o.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1))
		}, "not in canonical form"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := UnpackOpts(format, marshal(tc.edit))
			require.ErrorContains(t, err, tc.err)
		})
	}
}

// TestUnpackOpts_RefusesLongFee checks that a packed fee whose decimal string
// would be long is refused before anything writes it out.
func TestUnpackOpts_RefusesLongFee(t *testing.T) {
	var format llotypes.ReportFormat = llotypes.ReportFormatEVMABIEncodeUnpacked
	for _, fee := range []string{"1e999999999", "-1e999999999", "1e-999999999", "1e64"} {
		b, err := proto.Marshal(&LLOEVMABIOptsProto{FeedID: make([]byte, 32), BaseUSDFee: fee})
		require.NoError(t, err)
		_, err = UnpackOpts(format, b)
		require.ErrorContains(t, err, "fee too long", fee)
	}
	for _, fee := range []string{"0.32", "123456789.123456789", "1e10", "-0.5"} {
		d, err := decimal.NewFromString(fee)
		require.NoError(t, err)
		require.GreaterOrEqual(t, feeChars(d), int64(len(d.String())), fee)
		require.LessOrEqual(t, feeChars(d), int64(maxFeeChars), fee)
	}
}

// TestUnpackOpts_RefusesOversizedFields checks that fields which cost more to
// unpack than their length suggests are refused by length.
func TestUnpackOpts_RefusesOversizedFields(t *testing.T) {
	var format llotypes.ReportFormat = llotypes.ReportFormatEVMABIEncodeUnpacked
	multiplier := make([]byte, maxMultiplierBytes+1)
	multiplier[0] = 1
	entries := make([]*LLOEVMABIEntryProto, maxPackedABIEntries+1)
	for i := range entries {
		entries[i] = &LLOEVMABIEntryProto{}
	}
	for name, tc := range map[string]struct {
		pb  *LLOEVMABIOptsProto
		err string
	}{
		"fee": {&LLOEVMABIOptsProto{BaseUSDFee: strings.Repeat("1", maxFeeChars+1)}, "fee of 65 characters"},
		"multiplier": {&LLOEVMABIOptsProto{BaseUSDFee: "1", Abi: []*LLOEVMABIEntryProto{
			{Type: "int256", Multiplier: &LLOEVMABIEntryProto_MultiplierBytes{MultiplierBytes: multiplier}},
		}}, "multiplier of 33 bytes"},
		"ABI entries": {&LLOEVMABIOptsProto{BaseUSDFee: "1", Abi: entries}, "more than 546 ABI entries"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.pb.FeedID = make([]byte, 32)
			b, err := proto.Marshal(tc.pb)
			require.NoError(t, err)
			_, err = UnpackOpts(format, b)
			require.ErrorContains(t, err, tc.err)
		})
	}

	// Opts with one entry more than maxPackedABIEntries are longer than
	// admission allows, however short each entry.
	canonical, err := json.Marshal(evmABIOpts{ABI: make([]evmABIEntry, maxPackedABIEntries+1)})
	require.NoError(t, err)
	require.Greater(t, len(canonical), MaxChannelOptsBytes)
}

// TestUnpackOpts_CopiesPacked checks that the memo keeps no slice the caller
// passed in.
func TestUnpackOpts_CopiesPacked(t *testing.T) {
	var format llotypes.ReportFormat = llotypes.ReportFormatEVMABIEncodeUnpacked
	feedID := make([]byte, 32)
	feedID[0] = 0x77
	packed, err := proto.Marshal(&LLOEVMABIOptsProto{FeedID: feedID, ExpirationWindow: 5, BaseUSDFee: "0.77"})
	require.NoError(t, err)
	canonical, err := UnpackOpts(format, packed)
	require.NoError(t, err)
	want := bytes.Clone(packed)
	packed[len(packed)-1] ^= 1
	got, ok := PackOpts(format, canonical)
	require.True(t, ok)
	require.Equal(t, want, got)
}

// TestPackMemo_BoundedInBytes checks that entries for large opts empty the
// memo before it holds more than maxPackMemoBytes.
func TestPackMemo_BoundedInBytes(t *testing.T) {
	pm := packMemoMaps{m: map[string]packEntry{}, unpacked: map[string][]byte{}}
	value := make([]byte, MaxChannelOptsBytes)
	for i := range 4 * maxPackMemoBytes / MaxChannelOptsBytes {
		key := strings.Repeat("x", MaxChannelOptsBytes-8) + fmt.Sprintf("%08d", i)
		pm.put(key, packEntry{packed: value, canonical: value})
		pm.putUnpacked(key, value)
		require.LessOrEqual(t, pm.mBytes, maxPackMemoBytes)
		require.LessOrEqual(t, pm.unpackedBytes, maxPackMemoBytes)
	}
}

// TestPackMemo_CountsEachEntryOnce checks that storing an entry the memo
// already holds does not count its bytes again.
func TestPackMemo_CountsEachEntryOnce(t *testing.T) {
	pm := packMemoMaps{m: map[string]packEntry{}, unpacked: map[string][]byte{}}
	value := []byte("value")
	for range 2 {
		pm.put("key", packEntry{packed: value, canonical: value})
		pm.putUnpacked("key", value)
	}
	require.Equal(t, len("key")+2*len(value), pm.mBytes)
	require.Equal(t, len("key")+len(value), pm.unpackedBytes)
}

func TestChannelDefinitionPackedProto(t *testing.T) {
	cd := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked,
		Streams:      []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}},
		Opts:         CanonicalOpts(llotypes.ReportFormatEVMABIEncodeUnpacked, []byte(evmABIOptsJSON)),
	}
	pb := ChannelDefinitionToPackedProto(cd)
	require.Empty(t, pb.Opts)
	require.NotEmpty(t, pb.PackedOpts)
	got, err := ChannelDefinitionFromPackedProto(pb)
	require.NoError(t, err)
	require.True(t, cd.Equals(got))

	pb.Opts = []byte(`{}`)
	_, err = ChannelDefinitionFromPackedProto(pb)
	require.ErrorContains(t, err, "both opts and packed opts")
}

// BenchmarkPackOpts measures a pack the memo does not hold.
func BenchmarkPackOpts(b *testing.B) {
	opts := []byte(evmABIOptsJSON)
	for b.Loop() {
		if e := packEVMABIOpts(opts); e.packed == nil {
			b.Fatal("did not pack")
		}
	}
}

// BenchmarkUnpackOpts measures an unpack the memo does not hold.
func BenchmarkUnpackOpts(b *testing.B) {
	packed, _ := PackOpts(llotypes.ReportFormatEVMABIEncodeUnpacked, []byte(evmABIOptsJSON))
	for b.Loop() {
		var o evmABIOpts
		if err := o.unpack(packed); err != nil {
			b.Fatal(err)
		}
		if _, err := json.Marshal(o); err != nil {
			b.Fatal(err)
		}
	}
}
