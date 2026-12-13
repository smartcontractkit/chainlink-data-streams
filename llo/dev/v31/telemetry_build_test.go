package llo

import (
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
)

// referenceMakeTelemetry is makeTelemetry as it was before it read the
// columns directly: through the map the columns stand in for, with every
// value encoded and sized by the protocol package.
func referenceMakeTelemetry(t *attributedObservationTelemeter, seqNr, agreedTs uint64, ao attributedObservation) []*protocol.LLOAttributedObservationTelemetry {
	header := func() *protocol.LLOAttributedObservationTelemetry {
		return &protocol.LLOAttributedObservationTelemetry{
			ConfigDigest:                          t.configDigest[:],
			SeqNr:                                 seqNr,
			DonId:                                 t.donID,
			Observer:                              uint32(ao.observer),
			Emitter:                               uint32(t.emitter),
			OracleObservationTimestampNanoseconds: ao.obs.ObservationTimestampNanoseconds,
			AgreedObservationTimestampNanoseconds: agreedTs,
			CycleStartSeqNr:                       ao.obs.CycleStartSeqNr,
			AgreedCycleStartTimestampNanoseconds:  ao.agreedCycleStartTimestampNanos,
			ObservedTimestampNanoseconds:          ao.obs.ObservedTimestampNanoseconds,
		}
	}

	first := header()
	if len(ao.obs.RemoveChannelIDs) > 0 {
		first.RemoveChannelIds = make([]uint32, 0, len(ao.obs.RemoveChannelIDs))
		for id := range ao.obs.RemoveChannelIDs {
			first.RemoveChannelIds = append(first.RemoveChannelIds, id)
		}
		slices.Sort(first.RemoveChannelIds)
	}
	if len(ao.obs.UpdateChannelDefinitions) > 0 {
		first.UpdateChannelDefinitions = make(map[uint32]*protocol.LLOChannelDefinitionProto, len(ao.obs.UpdateChannelDefinitions))
		for id, cd := range ao.obs.UpdateChannelDefinitions {
			first.UpdateChannelDefinitions[id] = protocol.ChannelDefinitionToProto(cd)
		}
	}

	streamValues := ao.obs.streamValues()
	ids := make([]llotypes.StreamID, 0, len(streamValues))
	for id, sv := range streamValues {
		if sv != nil {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)

	headerSize := proto.Size(header())
	parts := []*protocol.LLOAttributedObservationTelemetry{first}
	cur, size := first, proto.Size(first)
	for _, id := range ids {
		pv, err := protocol.StreamValueToProto(streamValues[id])
		if err != nil {
			t.lggr.Warnw("Error making attributed observation telemetry", "seqNr", seqNr, "observer", ao.observer, "streamID", id, "err", err)
			continue
		}
		entry := referenceEntrySize(id, pv)
		if size+entry > t.maxBytes && size > headerSize {
			cur = header()
			size = headerSize
			parts = append(parts, cur)
		}
		if cur.StreamValues == nil {
			cur.StreamValues = make(map[uint32]*protocol.LLOStreamValue)
		}
		cur.StreamValues[id] = pv
		size += entry
	}
	return parts
}

func referenceEntrySize(id llotypes.StreamID, v *protocol.LLOStreamValue) int {
	n := protowire.SizeTag(1) + protowire.SizeVarint(uint64(id)) +
		protowire.SizeTag(2) + protowire.SizeBytes(proto.Size(v))
	return protowire.SizeTag(9) + protowire.SizeBytes(n)
}

func Test_appendDecimalBinary(t *testing.T) {
	coefs := []int64{0, 1, -1, 127, 128, 255, 256, -256, 1 << 32, math.MaxInt64, math.MinInt64, math.MinInt64 + 1}
	exps := []int32{0, 1, -1, -18, math.MaxInt32, math.MinInt32}
	r := rand.New(rand.NewPCG(3, 4))
	for range 1000 {
		coefs = append(coefs, int64(r.Uint64())>>r.IntN(64))
	}
	for _, c := range coefs {
		for _, e := range exps {
			want, err := decimal.New(c, e).MarshalBinary()
			require.NoError(t, err)
			got := appendDecimalBinary([]byte{9}, c, e)
			require.Equal(t, want, got[1:], "coef %d exp %d", c, e)
			require.LessOrEqual(t, len(want), maxDecimalBinaryLen)
		}
	}
}

func Test_streamValueSize(t *testing.T) {
	for _, typ := range []protocol.LLOStreamValue_Type{protocol.LLOStreamValue_Decimal, protocol.LLOStreamValue_Quote, protocol.LLOStreamValue_TimestampedStreamValue, 200} {
		for _, n := range []int{0, 1, 127, 128, 16383, 16384} {
			v := &protocol.LLOStreamValue{Type: typ, Value: make([]byte, n)}
			require.Equal(t, proto.Size(v), streamValueSize(v), "type %d, %d bytes", typ, n)
		}
	}
}

// randomTelemetryObservation returns an observation whose values cover every
// kind: decimals that fit the columns, decimals that don't, quotes,
// timestamped values and nils. It comes in map form, or in columns when
// columns is set.
func randomTelemetryObservation(r *rand.Rand, columns bool) Observation {
	dec := func() decimal.Decimal {
		switch r.IntN(4) {
		case 0:
			return decimal.New(0, int32(r.IntN(40))-20)
		case 1:
			return decimal.New(int64(r.Uint64()), int32(r.IntN(40))-20)
		case 2:
			// Wider than an int64, so it stays out of the columns.
			c := new(big.Int).Lsh(big.NewInt(int64(r.IntN(1000)+1)), 64)
			if r.IntN(2) == 0 {
				c.Neg(c)
			}
			return decimal.NewFromBigInt(c, -int32(r.IntN(20)))
		default:
			return decimal.New(int64(r.IntN(2000))-1000, -int32(r.IntN(10)))
		}
	}
	values := protocol.StreamValues{}
	for range r.IntN(300) {
		id := llotypes.StreamID(r.IntN(2000))
		switch r.IntN(10) {
		case 0:
			values[id] = nil
		case 1:
			values[id] = &protocol.Quote{Bid: dec(), Benchmark: dec(), Ask: dec()}
		case 2:
			values[id] = &protocol.TimestampedStreamValue{ObservedAtNanoseconds: r.Uint64(), StreamValue: protocol.ToDecimal(dec())}
		default:
			values[id] = protocol.ToDecimal(dec())
		}
	}
	obs := Observation{
		ObservationTimestampNanoseconds: r.Uint64(),
		CycleStartSeqNr:                 r.Uint64N(100),
		ObservedTimestampNanoseconds:    r.Uint64(),
	}
	if r.IntN(3) == 0 {
		obs.RemoveChannelIDs = map[llotypes.ChannelID]struct{}{llotypes.ChannelID(r.IntN(9)): {}, 42: {}}
		obs.UpdateChannelDefinitions = llotypes.ChannelDefinitions{7: {ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}}}}
	}
	if columns {
		obs.columns = columnsOf(values)
	} else {
		obs.StreamValues = values
	}
	return obs
}

func requireSameTelemetry(t *testing.T, tel *attributedObservationTelemeter, ao attributedObservation) {
	t.Helper()
	want := referenceMakeTelemetry(tel, 9, 5678, ao)
	got := tel.makeTelemetry(9, 5678, ao)
	require.Len(t, got, len(want), "parts")
	for i := range want {
		require.True(t, proto.Equal(want[i], got[i]), "part %d differs", i)
	}
}

func Test_AttributedObservationTelemetry_MatchesReference(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	for i := range 2000 {
		tel := newAttributedObservationTelemeter(logger.Test(t), nil, ocrtypes.ConfigDigest{1}, 7, 3)
		if i%2 == 0 {
			tel.maxBytes = 1 + r.IntN(3000)
		}
		obs := randomTelemetryObservation(r, i%3 != 0)
		requireSameTelemetry(t, tel, attributedObservation{observer: 4, obs: obs, agreedCycleStartTimestampNanos: r.Uint64()})
	}
}

func FuzzAttributedObservationTelemetry(f *testing.F) {
	f.Add(uint64(1), uint16(0), true)
	f.Add(uint64(2), uint16(300), false)
	f.Fuzz(func(t *testing.T, seed uint64, maxBytes uint16, columns bool) {
		r := rand.New(rand.NewPCG(seed, 0))
		tel := newAttributedObservationTelemeter(logger.Test(t), nil, ocrtypes.ConfigDigest{1}, 7, 3)
		if maxBytes > 0 {
			tel.maxBytes = int(maxBytes)
		}
		requireSameTelemetry(t, tel, attributedObservation{observer: 4, obs: randomTelemetryObservation(r, columns)})
	})
}
