package llo

import (
	"context"
	"math/big"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-data-streams/llo/dev/v31/llotest"
	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// Typed aggregation is node-local and the blob codec is rolled out one node
// at a time, so nodes that differ in either must still agree on every
// precursor and every KV write. The fuzzer picks the oracles, their values
// and what the faulty ones send.
func FuzzTypedAggregationSameRound(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{3, 3, 1, 0, 0, 9, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4})
	f.Add([]byte{0, 2, 2, 7, 7, 7, 1, 1, 1, 5, 5, 5, 0xff, 0x80, 0x10, 2, 2, 2, 2, 2, 2, 2})
	f.Fuzz(func(t *testing.T, data []byte) {
		src := &fuzzSource{b: data}
		n := 4 + src.intn(4)
		c := stateTransitionBenchCase{n: n, f: (n - 1) / 3, channels: 12, streams: 10, payloadStreamsPerChannel: 3}
		defs := benchChannelDefinitions(c)
		for id, cd := range defs {
			if id%4 == 0 {
				for i := 2; i < len(cd.Streams); i++ {
					cd.Streams[i].Aggregator = llotypes.AggregatorMode
				}
				defs[id] = cd
			}
		}
		nStreams := llotypes.StreamID(c.streams + 2) //nolint:gosec // G115 small

		// A node for each combination of typed aggregation and the codec honest
		// oracles write.
		type node struct {
			p        *Plugin
			kv       *memKV
			columnar bool
		}
		var nodes []node
		for _, typed := range []bool{false, true} {
			for _, columnar := range []bool{false, true} {
				p := benchStateTransitionPlugin(c)
				p.BlobPayloads = newBlobPayloadCache()
				p.BlobPayloads.typed = typed
				nodes = append(nodes, node{p: p, kv: newMemKV(), columnar: columnar})
			}
		}
		blobs := llotest.NewBlobBroadcastFetcher()
		ctx := context.Background()
		bootstrap := make([]ocrtypes.AttributedObservation, n)
		for o := range n {
			bootstrap[o] = ao(o, nil)
		}
		for _, x := range nodes {
			_, err := x.p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, bootstrap, x.kv, blobs)
			require.NoError(t, err)
			require.NoError(t, writeChannelState(x.kv, 1, defs))
		}

		// Honest readings are near a level per stream. Some levels are zero,
		// so honest values fall on both sides of zero.
		level := make([]int64, nStreams+1)
		for s := range level {
			switch src.intn(4) {
			case 1:
				level[s] = 0
			case 2:
				level[s] = int64(src.uint16())
			default:
				level[s] = 1_000_000 + int64(s)*1_000
			}
		}
		faulty := make([]bool, n)
		for range c.f {
			if src.intn(3) != 0 {
				faulty[src.intn(n)] = true
			}
		}

		broadcast := func(seqNr uint64, payload []byte) []byte {
			h, err := blobs.BroadcastBlob(ctx, payload, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: seqNr + 10})
			require.NoError(t, err)
			hb, err := h.MarshalBinary()
			require.NoError(t, err)
			return hb
		}
		encode := func(columnar bool, sv protocol.StreamValues, cycle, observed uint64) []byte {
			var payload []byte
			var err error
			if columnar {
				payload, err = compressedColumnarBlob(sv, cycle, observed)
			} else {
				payload, err = marshalStreamValues(sv, cycle, observed)
			}
			if err != nil {
				return nil
			}
			return payload
		}

		ts := uint64(1_000) * rigSecond
		rounds := 2 + src.intn(3)
		for seqNr := uint64(2); seqNr < uint64(2+rounds); seqNr++ {
			ts += rigSecond
			// The observations the oracles send, one set per honest codec.
			obs := [2][]ocrtypes.AttributedObservation{}
			for o := range n {
				cycle, observed := seqNr-1, ts
				var handles [2][][]byte
				switch {
				case src.intn(8) == 7:
					// Absent this round.
					continue
				case faulty[o]:
					if src.intn(4) == 0 {
						cycle -= min(cycle-1, uint64(src.intn(MaxStreamValueAgeRounds+3))) //nolint:gosec // G115 small
					}
					// A faulty oracle sends the same blobs whatever the
					// honest codec. It picks the codec and values of each
					// blob, and may send bytes no encoder writes.
					for range 1 + src.intn(3) {
						var payload []byte
						switch src.intn(8) {
						case 0:
							payload = src.bytes(src.intn(64))
						default:
							// Mostly the channels' streams, near the honest
							// levels or not, and a few others.
							sv := src.streamValues(4, true)
							for s := llotypes.StreamID(1); s <= nStreams; s++ {
								switch src.intn(8) {
								case 0:
									sv[s] = src.streamValue(true)
								case 1:
									sv[s] = protocol.ToDecimal(negativeZero(-6))
								case 2:
									delete(sv, s)
								default:
									sv[s] = protocol.ToDecimal(decimal.New(level[s]+int64(src.intn(7))-3, -6))
								}
							}
							payload = encode(src.bool(), sv, cycle, observed)
						}
						if payload == nil {
							continue
						}
						hb := broadcast(seqNr, payload)
						handles[0] = append(handles[0], hb)
						handles[1] = append(handles[1], hb)
					}
				default:
					if src.intn(4) == 3 {
						cycle -= min(cycle-1, uint64(src.intn(MaxStreamValueAgeRounds+2))) //nolint:gosec // G115 small
					}
					if src.intn(4) == 3 {
						observed -= uint64(src.intn(4)) * rigSecond //nolint:gosec // G115 small
					}
					sv := protocol.StreamValues{}
					for s := llotypes.StreamID(1); s <= nStreams; s++ {
						coef := big.NewInt(level[s] + int64(src.intn(7)) - 3)
						exp := int32(-6)
						switch src.intn(16) {
						case 11:
							continue
						case 12:
							// The same value at another scale.
							coef.Mul(coef, big.NewInt(10))
							exp = -7
						case 13:
							coef.Lsh(coef, 70)
						case 14:
							exp = protocol.MaxDecimalExponent - int32(src.intn(3)) //nolint:gosec // G115 small
						case 15:
							sv[s] = &protocol.Quote{Bid: decimal.NewFromBigInt(coef, exp), Benchmark: decimal.NewFromBigInt(coef, exp), Ask: decimal.NewFromBigInt(coef, exp)}
							continue
						}
						sv[s] = protocol.ToDecimal(decimal.NewFromBigInt(coef, exp))
					}
					for k, columnar := range []bool{false, true} {
						if payload := encode(columnar, sv, cycle, observed); payload != nil {
							handles[k] = append(handles[k], broadcast(seqNr, payload))
						}
					}
				}
				for k := range handles {
					b, err := encodeObservation(Observation{
						ObservationTimestampNanoseconds: ts,
						SupportedReportFormats:          formatSet(llotypes.ReportFormatEVMABIEncodeUnpacked),
					}, handles[k])
					require.NoError(t, err)
					obs[k] = append(obs[k], ao(o, b))
				}
			}

			var want []byte
			var wantErr error
			var wantValid []bool
			for i, x := range nodes {
				k := 0
				if x.columnar {
					k = 1
				}
				// libocr hands the state transition only observations this
				// node validated, and nodes must agree on which those are.
				var valid []ocrtypes.AttributedObservation
				var isValid []bool
				for _, a := range obs[k] {
					err := x.p.ValidateObservation(ctx, seqNr, ocrtypes.AttributedQuery{}, a, x.kv, blobs)
					isValid = append(isValid, err == nil)
					if err == nil {
						valid = append(valid, a)
					}
				}
				if i == 0 {
					wantValid = isValid
				}
				require.Equal(t, wantValid, isValid, "node %d seqNr %d", i, seqNr)
				if !x.p.hasObservationQuorum(valid) {
					// No round on any node.
					return
				}
				got, err := x.p.StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, valid, x.kv, blobs)
				if i == 0 {
					want, wantErr = got, err
					continue
				}
				require.Equal(t, wantErr == nil, err == nil, "node %d seqNr %d: %v vs %v", i, seqNr, wantErr, err)
				require.Equal(t, []byte(want), []byte(got), "node %d seqNr %d", i, seqNr)
				require.Equal(t, nodes[0].kv.m, x.kv.m, "node %d seqNr %d", i, seqNr)
			}
			if wantErr != nil {
				return
			}
		}
	})
}
