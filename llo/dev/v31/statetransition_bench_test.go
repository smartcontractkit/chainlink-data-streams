package llo

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-data-streams/llo/dev/v31/llotest"
	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
	"github.com/smartcontractkit/chainlink-data-streams/llo/reportcodec/evm"
)

// StateTransition benchmarks for a steady round: no channel votes, every
// oracle observing every stream, every channel reportable.
//
// Channels are EVMABIEncodeUnpacked with production shaped opts: the native and
// LINK price streams shared by every channel, followed by
// payloadStreamsPerChannel int192 payload streams.
//
// Each oracle observes slightly different values, so their blob payloads are
// distinct and every one is decoded. The blob payload memo is disabled, which
// is the cost of a round whose observations ValidateObservation did not
// already decode.

type stateTransitionBenchCase struct {
	n, f                     int
	channels, streams        int
	payloadStreamsPerChannel int
	// missing is how many oracles leave out each payload stream. They are
	// picked at random per stream, as when data sources cover different
	// streams.
	missing int
}

func (c stateTransitionBenchCase) String() string {
	return fmt.Sprintf("n=%d/channels=%d/streams=%d", c.n, c.channels, c.streams)
}

var stateTransitionBenchCases = []stateTransitionBenchCase{
	{n: 4, f: 1, channels: 100, streams: 300, payloadStreamsPerChannel: 3},
	{n: 16, f: 5, channels: 1000, streams: 3000, payloadStreamsPerChannel: 3},
	{n: 31, f: 10, channels: 2000, streams: 5000, payloadStreamsPerChannel: 3},
}

func benchStateTransitionPlugin(c stateTransitionBenchCase) *Plugin {
	return &Plugin{
		allowColumnarBlobs:                  true,
		ConfigDigest:                        ocrtypes.ConfigDigest{1, 2, 3},
		Logger:                              logger.Nop(),
		N:                                   c.n,
		F:                                   c.f,
		ReportCodecs:                        map[llotypes.ReportFormat]protocol.ReportCodec{llotypes.ReportFormatEVMABIEncodeUnpacked: evm.NewReportCodecEVMABIEncodeUnpacked(logger.Nop(), 1)},
		ChannelCache:                        protocol.NewChannelCache(),
		DefaultMinReportIntervalNanoseconds: 0,
		AggregationFaultTolerance:           c.f,
	}
}

// The native and LINK price streams every channel reports first.
const (
	benchNativeStreamID = llotypes.StreamID(1)
	benchLinkStreamID   = llotypes.StreamID(2)
)

// benchChannelDefinitions spreads payloadStreamsPerChannel median streams per
// channel over the payload stream pool, so streams are shared between
// channels.
func benchChannelDefinitions(c stateTransitionBenchCase) llotypes.ChannelDefinitions {
	type abiEntry struct {
		Multiplier string            `json:"multiplier"`
		StreamID   llotypes.StreamID `json:"streamID"`
		Type       string            `json:"type"`
	}
	type abiOpts struct {
		ABI              []abiEntry `json:"abi"`
		BaseUSDFee       string     `json:"baseUSDFee"`
		ExpirationWindow uint32     `json:"expirationWindow"`
		FeedID           string     `json:"feedID"`
	}

	defs := make(llotypes.ChannelDefinitions, c.channels)
	for i := range c.channels {
		streams := []llotypes.Stream{
			{StreamID: benchNativeStreamID, Aggregator: llotypes.AggregatorMedian},
			{StreamID: benchLinkStreamID, Aggregator: llotypes.AggregatorMedian},
		}
		opts := abiOpts{
			BaseUSDFee:       "0.32",
			ExpirationWindow: 2592000,
			FeedID:           fmt.Sprintf("0x%064x", i+1),
		}
		for k := range c.payloadStreamsPerChannel {
			sid := benchLinkStreamID + 1 + llotypes.StreamID((i*c.payloadStreamsPerChannel+k)%c.streams) //nolint:gosec // G115 bounded by the case
			streams = append(streams, llotypes.Stream{StreamID: sid, Aggregator: llotypes.AggregatorMedian})
			opts.ABI = append(opts.ABI, abiEntry{Multiplier: "1000000000000000000", StreamID: sid, Type: "int192"})
		}
		raw, err := json.Marshal(opts)
		if err != nil {
			panic(err)
		}
		defs[llotypes.ChannelID(i+1)] = llotypes.ChannelDefinition{ //nolint:gosec // G115 bounded by the case
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked,
			Streams:      streams,
			Opts:         raw,
		}
	}
	return defs
}

// benchObservationHandles broadcasts one stream value payload per oracle, with
// its cycle started at cycleStartSeqNr, and returns each oracle's marshaled
// blob handle.
func benchObservationHandles(b *testing.B, c stateTransitionBenchCase, codec benchBlobCodec, blobs *llotest.BlobBroadcastFetcher, cycleStartSeqNr uint64) [][]byte {
	b.Helper()
	handles := make([][]byte, c.n)
	absent := make([]uint64, c.streams+2)
	if c.missing > 0 {
		rng := rand.New(rand.NewPCG(51, 81))
		for s := 2; s < len(absent); s++ {
			for _, o := range rng.Perm(c.n)[:c.missing] {
				absent[s] |= 1 << o
			}
		}
	}
	for o := range c.n {
		values := make(protocol.StreamValues, c.streams+2)
		for s := range c.streams + 2 {
			if absent[s]&(1<<o) != 0 {
				continue
			}
			values[llotypes.StreamID(s+1)] = protocol.ToDecimal(decimal.New(int64(1_000_000_000+s*1_000+o), -8)) //nolint:gosec // G115 bounded by the case
		}
		payload, err := codec.encode(values, cycleStartSeqNr, 0)
		require.NoError(b, err)
		handle, err := blobs.BroadcastBlob(context.Background(), payload, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: 0})
		require.NoError(b, err)
		handles[o], err = handle.MarshalBinary()
		require.NoError(b, err)
	}
	return handles
}

type benchBlobCodec struct {
	name   string
	encode func(protocol.StreamValues, uint64, uint64) ([]byte, error)
}

var benchBlobCodecs = []benchBlobCodec{
	{"proto+zstd", marshalStreamValues},
	{"columnar+zstd", compressedColumnarBlob},
}

func BenchmarkStateTransition(b *testing.B) {
	for _, codec := range benchBlobCodecs {
		for _, c := range stateTransitionBenchCases {
			b.Run(codec.name+"/"+c.String(), func(b *testing.B) {
				benchStateTransition(b, c, codec, false)
			})
		}
	}
	for _, c := range stateTransitionBenchCases {
		b.Run("columnar+typed/"+c.String(), func(b *testing.B) {
			benchStateTransition(b, c, benchBlobCodecs[1], true)
		})
	}
}

func benchStateTransition(b *testing.B, c stateTransitionBenchCase, codec benchBlobCodec, typed bool) {
	ctx := context.Background()
	p := benchStateTransitionPlugin(c)
	p.BlobPayloads = newBlobPayloadCache()
	p.BlobPayloads.typed = typed

	const second = uint64(1_000_000_000)
	ts := 1_000 * second
	// round builds the observations for seqNr. Each oracle's blob
	// cycle starts in that round, as the blob pump's freshest cycle
	// does, so every contribution is fresh. The blobs go to a new
	// fetcher so earlier rounds' blobs are not retained.
	round := func(seqNr uint64) ([]ocrtypes.AttributedObservation, *llotest.BlobBroadcastFetcher) {
		blobs := llotest.NewBlobBroadcastFetcher()
		handles := benchObservationHandles(b, c, codec, blobs, seqNr)
		aos := make([]ocrtypes.AttributedObservation, c.n)
		for o := range c.n {
			obs, err := encodeObservation(Observation{
				ObservationTimestampNanoseconds: ts,
				SupportedReportFormats:          formatSet(llotypes.ReportFormatEVMABIEncodeUnpacked),
			}, [][]byte{handles[o]})
			require.NoError(b, err)
			aos[o] = ao(o, obs)
		}
		return aos, blobs
	}

	// Bootstrap, then install the channels directly: voting them in
	// takes MaxObservationUpdateChannelDefinitionsLength per round.
	// Round 1 accepts only empty observations.
	kv := newMemKV()
	seqNr := uint64(1)
	bootstrap := make([]ocrtypes.AttributedObservation, c.n)
	for o := range c.n {
		bootstrap[o] = ao(o, nil)
	}
	_, err := p.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, bootstrap, kv, llotest.NewBlobBroadcastFetcher())
	require.NoError(b, err)
	seqNr++
	require.NoError(b, writeChannelState(kv, seqNr, benchChannelDefinitions(c)))

	// Two warm-up rounds: the first gives every channel a watermark,
	// the second is the first in which they report.
	var reportable int
	for range 2 {
		ts += second
		aos, blobs := round(seqNr)
		out, err := p.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, aos, kv, blobs)
		require.NoError(b, err)
		pre, err := decodePrecursor(out)
		require.NoError(b, err)
		reportable = len(pre.ReportableChannelIDs)
		seqNr++
	}
	require.Equal(b, c.channels, reportable, "steady round reports every channel")

	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		ts += second
		aos, blobs := round(seqNr)
		b.StartTimer()
		if _, err := p.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, aos, kv, blobs); err != nil {
			b.Fatal(err)
		}
		seqNr++
	}
	// The hot state is rewritten every round, so its stored size is
	// the per-round KV write the benchmark pays for.
	b.ReportMetric(float64(len(kv.m[string(keyHotState)])), "hotStateBytes")
}

// BenchmarkStateTransitionUnevenCoverage is the largest case with each
// payload stream left out by a few oracles, which gives most streams a
// distinct set of contributing observations.
func BenchmarkStateTransitionUnevenCoverage(b *testing.B) {
	for _, missing := range []int{0, 1, 3, 6} {
		c := stateTransitionBenchCases[len(stateTransitionBenchCases)-1]
		c.missing = missing
		b.Run(fmt.Sprintf("missing=%d", missing), func(b *testing.B) {
			benchStateTransition(b, c, benchBlobCodecs[1], true)
		})
	}
}
func BenchmarkStateTransitionWideCoefficients(b *testing.B) {
	c := stateTransitionBenchCases[2]
	for _, tc := range []struct {
		name             string
		pct              int
		proto, oneNarrow bool
	}{
		{"wide0", 0, false, false},
		{"wide1", 1, false, false},
		{"wide50", 50, false, false},
		{"wide100", 100, false, false},
		{"proto-wide", 100, true, false},
		{"one-narrow", 100, false, true},
	} {
		for _, typed := range []bool{false, true} {
			sender := 0
			codec := benchBlobCodec{encode: func(v protocol.StreamValues, seq, ts uint64) ([]byte, error) {
				sender++
				if tc.oneNarrow && (sender-1)%c.n == 0 {
					return compressedColumnarBlob(v, seq, ts)
				}
				// Widen the coefficient without changing the price.
				for id, d := range v {
					if int(id-1)%100 < tc.pct {
						v[id] = protocol.ToDecimal(d.(*protocol.Decimal).Decimal().Mul(decimal.New(1000000000000, -12)))
					}
				}
				if tc.proto {
					return marshalStreamValues(v, seq, ts)
				}
				return compressedColumnarBlob(v, seq, ts)
			}}
			b.Run(fmt.Sprintf("%s/typed%t", tc.name, typed), func(b *testing.B) { benchStateTransition(b, c, codec, typed) })
		}
	}
}

func BenchmarkStateTransitionMixedSenders(b *testing.B) {
	c := stateTransitionBenchCases[2]
	for _, columnar := range []int{0, 1, c.n - 1, c.n} {
		for _, typed := range []bool{false, true} {
			b.Run(fmt.Sprintf("columnar=%d/typed=%t", columnar, typed), func(b *testing.B) {
				sender := 0
				codec := benchBlobCodec{encode: func(v protocol.StreamValues, cycle, ts uint64) ([]byte, error) {
					i := sender % c.n
					sender++
					if i < columnar {
						return compressedColumnarBlob(v, cycle, ts)
					}
					return marshalStreamValues(v, cycle, ts)
				}}
				benchStateTransition(b, c, codec, typed)
			})
		}
	}
}
