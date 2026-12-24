package llo

import (
	"encoding/base64"
	"fmt"
	"math/rand"
	reflect "reflect"
	"testing"
	"time"

	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

func Test_protoObservationCodec(t *testing.T) {
	t.Run("encode and decode empty struct", func(t *testing.T) {
		obs := Observation{}
		codec, err := NewProtoObservationCodec(logger.Nop(), true)
		require.NoError(t, err)
		obsBytes, err := codec.Encode(obs)
		require.NoError(t, err)

		obs2, err := codec.Decode(obsBytes)
		require.NoError(t, err)

		assert.Equal(t, obs, obs2)
	})
	t.Run("encode and decode with values", func(t *testing.T) {
		obs := Observation{
			AttestedPredecessorRetirement: []byte{1, 2, 3},
			ShouldRetire:                  true,
			UnixTimestampNanoseconds:      1234567890,
			RemoveChannelIDs: map[llotypes.ChannelID]struct{}{
				1: {},
				2: {},
			},
			UpdateChannelDefinitions: map[llotypes.ChannelID]llotypes.ChannelDefinition{
				3: {
					ReportFormat: llotypes.ReportFormatJSON,
					Streams:      []llotypes.Stream{{StreamID: 3, Aggregator: llotypes.AggregatorMedian}, {StreamID: 4, Aggregator: llotypes.AggregatorQuote}},
					Opts:         []byte(`{"foo":"bar"}`),
				},
			},
			StreamValues: map[llotypes.StreamID]protocol.StreamValue{
				4: protocol.ToDecimal(decimal.NewFromInt(123)),
				5: protocol.ToDecimal(decimal.NewFromInt(456)),
				6: (*protocol.Decimal)(nil),
				7: nil,
			},
		}

		codec, err := NewProtoObservationCodec(logger.Nop(), true)
		require.NoError(t, err)
		obsBytes, err := codec.Encode(obs)
		require.NoError(t, err)

		obs2, err := codec.Decode(obsBytes)
		require.NoError(t, err)

		expectedObs := obs
		delete(expectedObs.StreamValues, 6) // nils will be dropped
		delete(expectedObs.StreamValues, 7) // nils will be dropped

		assert.Equal(t, expectedObs, obs2)
	})
	t.Run("encode and decode preserves properties in channel definitions", func(t *testing.T) {
		obs := Observation{
			UnixTimestampNanoseconds: 1,
			UpdateChannelDefinitions: map[llotypes.ChannelID]llotypes.ChannelDefinition{
				1: {
					ReportFormat:           llotypes.ReportFormatJSON,
					Streams:                []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}},
					DisableNilStreamValues: true,
					Opts:                   []byte(`{}`),
					Tombstone:              false,
					Source:                 1,
				},
				2: {
					ReportFormat:           llotypes.ReportFormatJSON,
					Streams:                []llotypes.Stream{{StreamID: 2, Aggregator: llotypes.AggregatorQuote}},
					DisableNilStreamValues: false,
					Opts:                   []byte(`{}`),
					Tombstone:              true,
					Source:                 2,
				},
			},
		}
		codec, err := NewProtoObservationCodec(logger.Nop(), true)
		require.NoError(t, err)
		obsBytes, err := codec.Encode(obs)
		require.NoError(t, err)
		obs2, err := codec.Decode(obsBytes)
		require.NoError(t, err)
		assert.Equal(t, obs.UpdateChannelDefinitions, obs2.UpdateChannelDefinitions)
		assert.True(t, obs2.UpdateChannelDefinitions[1].DisableNilStreamValues)
		assert.False(t, obs2.UpdateChannelDefinitions[2].DisableNilStreamValues)
	})
	t.Run("decoding with invalid data", func(t *testing.T) {
		t.Run("not a protobuf", func(t *testing.T) {
			codec, err := NewProtoObservationCodec(logger.Nop(), true)
			require.NoError(t, err)
			_, err = codec.Decode([]byte("not a protobuf"))
			require.Error(t, err)

		})
		t.Run("duplicate RemoveChannelIDs", func(t *testing.T) {
			pbuf := &protocol.LLOObservationProto{
				RemoveChannelIDs: []uint32{1, 1},
			}

			compressor, err := newCompressor()
			require.NoError(t, err)
			obsBytes, err := proto.Marshal(pbuf)
			require.NoError(t, err)
			compressed, err := compressor.CompressObservation(obsBytes)
			require.NoError(t, err)

			codec, err := NewProtoObservationCodec(logger.Nop(), true)
			require.NoError(t, err)
			_, err = codec.Decode(compressed)
			require.EqualError(t, err, "failed to decode observation; duplicate channel ID in RemoveChannelIDs: 1")
		})
		t.Run("channel definition over MaxStreamsPerChannel", func(t *testing.T) {
			for _, compress := range []bool{false, true} {
				for _, tombstone := range []bool{false, true} {
					t.Run(fmt.Sprintf("compress=%v/tombstone=%v", compress, tombstone), func(t *testing.T) {
						codec, err := NewProtoObservationCodec(logger.Nop(), compress)
						require.NoError(t, err)
						obsWithStreams := func(n int) Observation {
							return Observation{UpdateChannelDefinitions: llotypes.ChannelDefinitions{
								7: {ReportFormat: llotypes.ReportFormatJSON, Tombstone: tombstone, Streams: make([]llotypes.Stream, n)},
							}}
						}

						atLimit, err := codec.Encode(obsWithStreams(protocol.MaxStreamsPerChannel))
						require.NoError(t, err)
						decoded, err := codec.Decode(atLimit)
						require.NoError(t, err)
						assert.Len(t, decoded.UpdateChannelDefinitions[7].Streams, protocol.MaxStreamsPerChannel)

						overLimit, err := codec.Encode(obsWithStreams(protocol.MaxStreamsPerChannel + 1))
						require.NoError(t, err)
						_, err = codec.Decode(overLimit)
						require.EqualError(t, err, fmt.Sprintf("failed to decode observation; ChannelDefinition with ID 7 has too many streams, got: %d/%d", protocol.MaxStreamsPerChannel+1, protocol.MaxStreamsPerChannel))
					})
				}
			}
		})
		t.Run("invalid LLOStreamValue", func(t *testing.T) {
			t.Run("nil/missing value", func(t *testing.T) {
				pbuf := &protocol.LLOObservationProto{
					StreamValues: map[uint32]*protocol.LLOStreamValue{
						1: &protocol.LLOStreamValue{Type: protocol.LLOStreamValue_Decimal, Value: nil},
					},
				}

				compressor, err := newCompressor()
				require.NoError(t, err)
				obsBytes, err := proto.Marshal(pbuf)
				require.NoError(t, err)
				compressed, err := compressor.CompressObservation(obsBytes)
				require.NoError(t, err)

				codec, err := NewProtoObservationCodec(logger.Nop(), true)
				require.NoError(t, err)
				_, err = codec.Decode(compressed)
				require.EqualError(t, err, "failed to decode observation; invalid stream value for stream ID: 1; error decoding binary []: expected at least 4 bytes, got 0")
			})
			t.Run("unsupported type", func(t *testing.T) {
				pbuf := &protocol.LLOObservationProto{
					StreamValues: map[uint32]*protocol.LLOStreamValue{
						1: &protocol.LLOStreamValue{Type: 1000001, Value: []byte("foo")},
					},
				}

				compressor, err := newCompressor()
				require.NoError(t, err)
				obsBytes, err := proto.Marshal(pbuf)
				require.NoError(t, err)
				compressed, err := compressor.CompressObservation(obsBytes)
				require.NoError(t, err)

				codec, err := NewProtoObservationCodec(logger.Nop(), true)
				require.NoError(t, err)
				_, err = codec.Decode(compressed)
				require.EqualError(t, err, "failed to decode observation; invalid stream value for stream ID: 1; cannot unmarshal protobuf stream value; unknown StreamValueType 1000001")
			})

			t.Run("compressed observation", func(t *testing.T) {
				pbuf := &protocol.LLOObservationProto{
					StreamValues: map[uint32]*protocol.LLOStreamValue{},
				}

				var id uint32 = 0
				for i := 0; i <= 1000; i++ {
					pbuf.StreamValues[id+1] = &protocol.LLOStreamValue{Type: protocol.LLOStreamValue_Quote, Value: []byte(decimal.NewFromFloat(rand.Float64()).String())}
					pbuf.StreamValues[id+2] = &protocol.LLOStreamValue{Type: protocol.LLOStreamValue_Quote, Value: []byte(fmt.Sprintf("Q{Bid: %s, Benchmark: %s, Ask: %s}", decimal.NewFromFloat(rand.Float64()).String(), decimal.NewFromFloat(rand.Float64()).String(), decimal.NewFromFloat(rand.Float64()).String()))}
					id += 2
				}

				bp, err := proto.Marshal(pbuf)
				require.NoError(t, err)

				compressor, err := newCompressor()
				require.NoError(t, err)
				compressed, err := compressor.CompressObservation(bp)
				require.NoError(t, err)

				require.Greater(t, len(bp), len(compressed))

			})
		})
	})
	t.Run("legacy compatibility", func(t *testing.T) {
		codec, err := NewProtoObservationCodec(logger.Nop(), true)
		require.NoError(t, err)
		t.Run("encode includes both unixTimestampNanosecondsLegacy and unixTimestampNanoseconds", func(t *testing.T) {
			encoded, err := codec.Encode(Observation{UnixTimestampNanoseconds: uint64(12345 * time.Second)})
			require.NoError(t, err)

			compressor, err := newCompressor()
			require.NoError(t, err)
			uncompressed, err := compressor.DecompressObservation(encoded)
			require.NoError(t, err)

			pbuf := &protocol.LLOObservationProto{}
			require.NoError(t, proto.Unmarshal(uncompressed, pbuf))

			assert.Equal(t, uint64(12345*time.Second), pbuf.UnixTimestampNanoseconds)
			assert.Equal(t, int64(12345*time.Second), pbuf.UnixTimestampNanosecondsLegacy)
		})
		t.Run("decode converts int64 unixTimestampNanosecondsLegacy into uint64 observationTimestampNanoseconds", func(t *testing.T) {
			// Hardcoded binary encoded in legacy format:
			// It has UnixTimestampNanoseconds=1234567890
			b, err := base64.StdEncoding.DecodeString(`CgMBAgMQARjShdjMBCICAQIqIQgDEh0IAhIECAMQARIECAQQAxoNeyJmb28iOiJiYXIifTIaCAkSFggBEhIKBAAAAAASBAAAAAAaBAAAAAAyDAgEEggSBgAAAAACezINCAUSCRIHAAAAAAIByDIjCAgSHwgBEhsKBwAAAAACA/ISBwAAAAACA/MaBwAAAAACA/Q=`)
			require.NoError(t, err)

			compressor, err := newCompressor()
			require.NoError(t, err)
			compressed, err := compressor.CompressObservation(b)
			require.NoError(t, err)

			obs, err := codec.Decode(compressed)
			require.NoError(t, err)

			assert.Equal(t, uint64(1234567890), obs.UnixTimestampNanoseconds)
		})
		t.Run("decoding negative value fails", func(t *testing.T) {
			pbuf := &protocol.LLOObservationProto{
				UnixTimestampNanosecondsLegacy: -1,
			}
			b, err := proto.Marshal(pbuf)
			require.NoError(t, err)
			compressor, err := newCompressor()
			require.NoError(t, err)
			compressed, err := compressor.CompressObservation(b)
			require.NoError(t, err)
			_, err = codec.Decode(compressed)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to decode observation; cannot accept negative unix timestamp: -1")
		})
	})
}

func Fuzz_protoObservationCodec_Decode(f *testing.F) {
	f.Add([]byte("not a protobuf"))
	f.Add([]byte{0x0a, 0x00})             // empty protobuf
	f.Add([]byte{0x0a, 0x02, 0x08, 0x01}) // invalid protobuf
	f.Add(([]byte)(nil))
	f.Add([]byte{})

	obs := Observation{}
	codec, err := NewProtoObservationCodec(logger.Nop(), true)
	require.NoError(f, err)
	emptyPbuf, err := codec.Encode(obs)
	require.NoError(f, err)
	f.Add([]byte(emptyPbuf))

	obs = Observation{
		AttestedPredecessorRetirement: []byte{1, 2, 3},
		ShouldRetire:                  true,
		UnixTimestampNanoseconds:      1234567890,
		RemoveChannelIDs: map[llotypes.ChannelID]struct{}{
			1: {},
			2: {},
		},
		UpdateChannelDefinitions: map[llotypes.ChannelID]llotypes.ChannelDefinition{
			3: {
				ReportFormat: llotypes.ReportFormatJSON,
				Streams:      []llotypes.Stream{{StreamID: 3, Aggregator: llotypes.AggregatorMedian}, {StreamID: 4, Aggregator: llotypes.AggregatorQuote}},
				Opts:         []byte(`{"foo":"bar"}`),
			},
		},
		StreamValues: map[llotypes.StreamID]protocol.StreamValue{
			4: protocol.ToDecimal(decimal.NewFromInt(123)),
			5: protocol.ToDecimal(decimal.NewFromInt(456)),
			6: (*protocol.Decimal)(nil),
			7: nil,
			8: &protocol.Quote{
				Bid:       decimal.NewFromInt(1010),
				Benchmark: decimal.NewFromInt(1011),
				Ask:       decimal.NewFromInt(1012),
			},
			9:  &protocol.Quote{},
			10: (*protocol.Quote)(nil),
		},
	}

	valuesPbuf, err := codec.Encode(obs)
	require.NoError(f, err)
	f.Add([]byte(valuesPbuf))

	f.Fuzz(func(t *testing.T, data []byte) {
		// test that it doesn't panic, don't care about errors
		codec.Decode(data) //nolint:errcheck // test
	})
}

func Test_protoObservationCodec_Properties(t *testing.T) {
	properties := gopter.NewProperties(nil)

	codec, err := NewProtoObservationCodec(logger.Nop(), true)
	require.NoError(t, err)

	properties.Property("Encode/Decode", prop.ForAll(
		func(obs Observation) bool {
			b, err := codec.Encode(obs)
			require.NoError(t, err)
			obs2, err := codec.Decode(b)
			require.NoError(t, err)

			return equalObservations(obs, obs2)
		},
		gen.StrictStruct(reflect.TypeOf(&Observation{}), map[string]gopter.Gen{
			"AttestedPredecessorRetirement": genAttestedPredecessorRetirement(),
			"ShouldRetire":                  gen.Bool(),
			"UnixTimestampNanoseconds":      gen.UInt64(),
			"RemoveChannelIDs":              genRemoveChannelIDs(),
			"UpdateChannelDefinitions":      genChannelDefinitions(),
			"StreamValues":                  genStreamValuesMap(),
		}),
	))

	properties.TestingRun(t)
}
