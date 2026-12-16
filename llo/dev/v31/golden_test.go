package llo

import (
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	"github.com/smartcontractkit/libocr/commontypes"
)

// Golden tests freeze the wire format of the two records the plugin cannot
// change unilaterally: the precursor StateTransition hands to Reports, and the
// KeyValueState records every oracle replicates. A format change that is not
// accompanied by a deliberate golden update diverges oracles rather than
// failing loudly, so the bytes are asserted directly.
//
// Regenerate with: GOLDEN_UPDATE=1 go test ./llo/dev/v31/ -run Golden

const goldenDir = "testdata/golden"

// goldenBytes compares got against the committed golden file, or rewrites the
// file when GOLDEN_UPDATE is set.
func goldenBytes(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join(goldenDir, name)
	if os.Getenv("GOLDEN_UPDATE") != "" {
		require.NoError(t, os.WriteFile(path, got, 0o600))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "golden file not found; run with GOLDEN_UPDATE=1 to generate")
	require.Equal(t, hex.EncodeToString(want), hex.EncodeToString(got), "encoding of %s changed; every oracle must agree on these bytes", name)
}

// goldenPrecursor is the fully populated precursor the golden cases encode. It
// exercises every field, both stream value types, and out-of-order map keys so
// that the sorting the encoder does is part of what is frozen.
func goldenPrecursor() precursor {
	p := precursor{
		LifeCycleStage:                  llotypes.LifeCycleStage("production"),
		ObservationTimestampNanoseconds: 1_700_000_000_000_000_000,
		ChannelStateSeqNr:               42,
		ChannelDefinitions: llotypes.ChannelDefinitions{
			3: {
				ReportFormat: llotypes.ReportFormatEVMPremiumLegacy,
				Streams:      []llotypes.Stream{{StreamID: 300, Aggregator: llotypes.AggregatorQuote}},
				Opts:         []byte(`{"baseUSDFee":"0.1"}`),
			},
			1: {
				ReportFormat: llotypes.ReportFormatJSON,
				Streams:      []llotypes.Stream{{StreamID: 100, Aggregator: llotypes.AggregatorMedian}, {StreamID: 200, Aggregator: llotypes.AggregatorMode}},
				Opts:         []byte(`{"foo":"bar"}`),
			},
		},
		ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{3: 30, 1: 10},
		StreamAggregates: protocol.StreamAggregates{
			300: {llotypes.AggregatorQuote: &protocol.Quote{
				Bid:       decimal.NewFromInt(1010),
				Benchmark: decimal.NewFromInt(1011),
				Ask:       decimal.NewFromInt(1012),
			}},
			100: {
				llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(123)),
				llotypes.AggregatorMode:   protocol.ToDecimal(decimal.NewFromInt(124)),
			},
		},
		ReportableChannelIDs: []llotypes.ChannelID{1, 3},
	}
	// A negative zero, which travels outside the columns.
	p.StreamAggregates[400] = map[llotypes.Aggregator]protocol.StreamValue{llotypes.AggregatorMedian: protocol.ToDecimal(negativeZero(-8))}
	// Enough similar prices that zstd shrinks the precursor.
	for i := range 64 {
		p.StreamAggregates[llotypes.StreamID(1000+i)] = map[llotypes.Aggregator]protocol.StreamValue{
			llotypes.AggregatorMedian: protocol.ToDecimal(decimal.New(250_000_000_000+int64(i%4), -8)),
		}
	}
	return p
}

func Test_Golden_Precursor(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    precursor

		codec byte
	}{
		{"precursor_empty.bin", precursor{}, payloadCodecRaw},
		// Also freezes the zstd bitstream: a compress library bump that changes
		// it would split oracles on the precursor digest.
		{"precursor_full.bin", goldenPrecursor(), payloadCodecZstd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := encodePrecursor(tc.p)
			require.NoError(t, err)
			require.Equal(t, tc.codec, precursorFrame(t, b)[0])
			goldenBytes(t, tc.name, b)

			// The golden bytes must also decode back to the same projection, so
			// an accidental encode/decode asymmetry cannot hide behind a
			// regenerated file.
			want, err := os.ReadFile(filepath.Join(goldenDir, tc.name))
			require.NoError(t, err)
			require.Equal(t, normalizePrecursor(t, tc.p), decodeResolvedPrecursor(t, want))
		})
	}
}

// precursorFrame returns the framed part of an encoded precursor, after its
// format and channel state.
func precursorFrame(t *testing.T, b []byte) []byte {
	t.Helper()
	require.EqualValues(t, precursorFormat, b[0])
	b = b[1:]
	n, k := binary.Uvarint(b)
	require.Positive(t, k)
	return b[k+int(n):] //nolint:gosec // G115 test input
}

// normalizePrecursor fills in the empty maps decodePrecursor always returns, so
// that a nil-map input compares equal to its decoded form.
func normalizePrecursor(t *testing.T, p precursor) precursor {
	t.Helper()
	if p.ChannelState == nil && len(p.ChannelDefinitions) > 0 {
		b, err := encodeChannelStateRecord(p.ChannelDefinitions)
		require.NoError(t, err)
		p.ChannelState = b
	}
	if p.ChannelDefinitions == nil {
		p.ChannelDefinitions = llotypes.ChannelDefinitions{}
	}
	if p.ValidAfterNanoseconds == nil {
		p.ValidAfterNanoseconds = map[llotypes.ChannelID]uint64{}
	}
	if p.StreamAggregates == nil {
		p.StreamAggregates = protocol.StreamAggregates{}
	}
	return p
}

// decodeResolvedPrecursor decodes b and resolves its channel definitions with
// a fresh cache, giving the precursor Reports works from.
func decodeResolvedPrecursor(t *testing.T, b []byte) precursor {
	t.Helper()
	p, err := decodePrecursor(b)
	require.NoError(t, err)
	_, err = p.definitions(protocol.NewChannelCache())
	require.NoError(t, err)
	return p
}

func Test_Golden_KVRecords(t *testing.T) {
	p := goldenPrecursor()
	kv := newMemKV()

	require.NoError(t, writeLifecycle(kv, p.LifeCycleStage))
	require.NoError(t, writeChannelState(kv, p.ChannelStateSeqNr, p.ChannelDefinitions))
	require.NoError(t, writeHotState(kv,
		p.ObservationTimestampNanoseconds,
		p.ValidAfterNanoseconds,
		map[llotypes.ChannelID]llotypes.ChannelID{3: 2},
		[]llotypes.ChannelID{2, 3},
		nil,
		map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{
			300: {llotypes.AggregatorQuote: {ObservedAtNanoseconds: 3, StreamValue: &protocol.Quote{
				Bid:       decimal.NewFromInt(1010),
				Benchmark: decimal.NewFromInt(1011),
				Ask:       decimal.NewFromInt(1012),
			}}},
			100: {llotypes.AggregatorMedian: {ObservedAtNanoseconds: 1, StreamValue: protocol.ToDecimal(decimal.NewFromInt(123))}},
		},
		nil,
		logger.Test(t),
	))
	// Out-of-order oracles and formats, so the sorting the writer does is part
	// of what is frozen.
	require.NoError(t, writeCodecSupport(kv, goldenCodecSupport()))
	require.NoError(t, writeHistoryLayoutVersion(kv))
	require.NoError(t, writeHistoryIndex(kv, []histKey{
		{streamID: 100, aggregator: llotypes.AggregatorMedian},
		{streamID: 300, aggregator: llotypes.AggregatorQuote},
	}))

	for _, tc := range []struct {
		name string
		key  []byte
	}{
		{"kv_lifecycle.bin", keyLifecycle},
		{"kv_channel_state.bin", keyChannelState},
		{"kv_channel_seqnr.bin", keyChannelSeqNr},
		{"kv_hot_state.bin", keyHotState},
		{"kv_codec_support.bin", keyCodecSupport},
		{"kv_history_version.bin", keyHistoryVersion},
		{"kv_history_index.bin", keyHistoryIndex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, ok := kv.m[string(tc.key)]
			require.True(t, ok, "record %s was not written", tc.key)
			goldenBytes(t, tc.name, b)
		})
	}

	// The records must load back into the same projection the writers were
	// handed.
	s, err := loadKVState(kv, nil, logger.Test(t))
	require.NoError(t, err)
	require.Equal(t, p.LifeCycleStage, s.lifeCycleStage)
	require.Equal(t, p.ChannelStateSeqNr, s.channelStateSeqNr)
	require.Equal(t, p.ChannelDefinitions, s.channelDefinitions)
	require.Equal(t, p.ObservationTimestampNanoseconds, s.observationTimestampNs)
	require.Equal(t, p.ValidAfterNanoseconds, s.validAfterNanoseconds)
	require.Equal(t, map[llotypes.ChannelID]bool{3: true, 2: true}, s.reportedLastRound)
	require.Len(t, s.carryForward, 2)
	require.Equal(t, goldenCodecSupport(), s.codecSupport)

	version, err := readHistoryLayoutVersion(kv)
	require.NoError(t, err)
	require.Equal(t, historyLayoutVersion, version)
	index, err := readHistoryIndex(kv)
	require.NoError(t, err)
	require.Equal(t, []histKey{
		{streamID: 100, aggregator: llotypes.AggregatorMedian},
		{streamID: 300, aggregator: llotypes.AggregatorQuote},
	}, index)
}

// goldenCodecSupport is the codec support record the golden cases freeze: two
// oracles, disjoint sets, and neither oracles nor formats in ascending order.
func goldenCodecSupport() map[commontypes.OracleID]map[llotypes.ReportFormat]struct{} {
	return map[commontypes.OracleID]map[llotypes.ReportFormat]struct{}{
		3: {
			llotypes.ReportFormatJSON:             {},
			llotypes.ReportFormatEVMPremiumLegacy: {},
		},
		1: {
			llotypes.ReportFormatEVMPremiumLegacy: {},
		},
	}
}

func Test_Golden_KVHistoryRecords(t *testing.T) {
	const (
		sid = llotypes.StreamID(100)
		agg = llotypes.AggregatorMedian
	)

	kv := newMemKV()

	// One append per round, each round re-reading the stored window: that is the
	// only way to grow a chunk past a single record, and it exercises the stored
	// form rather than an in-memory shortcut.
	var set protocol.RingWriteSet
	for i := 1; i <= 3; i++ {
		w := readHistory(t, kv, sid, agg)
		if w == nil {
			w = protocol.NewRingWindow(nil)
		}
		_, err := w.SetRequiredCount(4)
		require.NoError(t, err)
		appended, err := w.Append(uint64(i)*1_000, protocol.ToDecimal(decimal.NewFromInt(int64(i))))
		require.NoError(t, err)
		require.True(t, appended)

		set = w.WriteSet()
		require.NotNil(t, set.Header)
		require.NotNil(t, set.Chunk)
		_, err = writeHistoryHeader(kv, sid, agg, set.Header)
		require.NoError(t, err)
		_, err = writeHistoryChunk(kv, sid, agg, set.Chunk)
		require.NoError(t, err)
	}

	goldenBytes(t, "kv_history_header.bin", kv.m[string(historyHeaderKey(sid, agg))])
	goldenBytes(t, "kv_history_chunk.bin", kv.m[string(historyChunkKey(sid, agg, set.Chunk.Slot()))])

	header, err := readHistoryHeader(kv, sid, agg)
	require.NoError(t, err)
	require.Equal(t, set.Header.Sequences(), header.Sequences())
	require.Equal(t, set.Header.Counts(), header.Counts())
	chunk, err := readHistoryChunk(kv, sid, agg, set.Chunk.Slot())
	require.NoError(t, err)
	require.Len(t, chunk.Records(), 3)
}

// Test_Golden_KVHistoryChunkCompressed freezes a full ring slot of realistic
// prices. Unlike the smaller golden records it compresses, so it is what
// catches a zstd bump that changes the bitstream of KV records.
func Test_Golden_KVHistoryChunkCompressed(t *testing.T) {
	const (
		sid = llotypes.StreamID(100)
		agg = llotypes.AggregatorMedian
	)

	kv := newMemKV()
	var set protocol.RingWriteSet
	for i := range protocol.MaxHistoryChunkRecords {
		w := readHistory(t, kv, sid, agg)
		if w == nil {
			w = protocol.NewRingWindow(nil)
		}
		_, err := w.SetRequiredCount(protocol.MaxHistoryChunkRecords)
		require.NoError(t, err)
		price := decimal.RequireFromString("3412.57").Add(decimal.New(int64(i%7), -2))
		appended, err := w.Append(1_700_000_000_000_000_000+uint64(i)*1_000_000_000, protocol.ToDecimal(price))
		require.NoError(t, err)
		require.True(t, appended)

		set = w.WriteSet()
		_, err = writeHistoryHeader(kv, sid, agg, set.Header)
		require.NoError(t, err)
		_, err = writeHistoryChunk(kv, sid, agg, set.Chunk)
		require.NoError(t, err)
	}

	b := kv.m[string(historyChunkKey(sid, agg, set.Chunk.Slot()))]
	require.Equal(t, payloadCodecZstd, b[0], "a full chunk must compress, or this golden freezes nothing")
	goldenBytes(t, "kv_history_chunk_full.bin", b)

	chunk, err := readHistoryChunk(kv, sid, agg, set.Chunk.Slot())
	require.NoError(t, err)
	require.Len(t, chunk.Records(), protocol.MaxHistoryChunkRecords)
}

// Test_Golden_KVKeys freezes the key layout. Keys are part of the replicated
// schema too: renaming one silently orphans the stored value on every node.
func Test_Golden_KVKeys(t *testing.T) {
	for _, tc := range []struct {
		want string
		key  string
	}{
		{"c/lifecycle", string(keyLifecycle)},
		{"c/defs", string(keyChannelState)},
		{"c/seqnr", string(keyChannelSeqNr)},
		{"r/agg", string(keyHotState)},
		{"hidx", string(keyHistoryIndex)},
		{"hv", string(keyHistoryVersion)},
	} {
		require.Equal(t, tc.want, tc.key)
	}
	require.Equal(t, "68682f0000006400000001", hex.EncodeToString(historyHeaderKey(100, llotypes.AggregatorMedian)))
	require.Equal(t, "68632f000000640000000100000007", hex.EncodeToString(historyChunkKey(100, llotypes.AggregatorMedian, 7)))
}
