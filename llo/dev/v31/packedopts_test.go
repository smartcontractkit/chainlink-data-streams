package llo

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
	"github.com/smartcontractkit/chainlink-data-streams/llo/reportcodec/evm"
)

// evmABIChannel is an EVM ABI channel whose opts are written the way a hand-made
// definitions file might be, not in canonical form.
func evmABIChannel(i int) llotypes.ChannelDefinition {
	return llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked,
		Streams: []llotypes.Stream{
			{StreamID: 1, Aggregator: llotypes.AggregatorMedian},
			{StreamID: 2, Aggregator: llotypes.AggregatorMedian},
			{StreamID: llotypes.StreamID(100 + i), Aggregator: llotypes.AggregatorMedian}, //nolint:gosec // G115 small constant
		},
		Opts: []byte(fmt.Sprintf(`{ "feedID": "0x%064X", "baseUSDFee": "0.10", "expirationWindow": 86400, "abi": [ { "type": "int192", "multiplier": "1000000000000000000" } ] }`, i)),
	}
}

func Test_PackedOpts_Onboarding(t *testing.T) {
	ctx := tests.Context(t)
	desired := llotypes.ChannelDefinitions{}
	for i := 1; i <= 3; i++ {
		desired[llotypes.ChannelID(i)] = evmABIChannel(i) //nolint:gosec // G115 small constant
	}
	p := testPlugin(t)
	p.ReportCodecs = map[llotypes.ReportFormat]protocol.ReportCodec{llotypes.ReportFormatEVMABIEncodeUnpacked: evm.NewReportCodecEVMABIEncodeUnpacked(logger.Test(t), 1)}
	p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: desired}
	p.ShouldRetireCache = &mockShouldRetireCache{}
	kv := newMemKV()
	_, err := p.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, emptyRound(), kv, testBlobs)
	require.NoError(t, err)

	vote := func(seqNr uint64) Observation {
		state, err := loadColdKVState(kv, p.ChannelCache)
		require.NoError(t, err)
		obs := Observation{ObservationTimestampNanoseconds: 1000 * seqNr}
		p.voteOnChannels(&obs, state)
		return obs
	}
	obs := vote(2)
	require.Len(t, obs.UpdateChannelDefinitions, 3)
	encoded := mustEncodeObs(t, obs)
	require.NoError(t, p.ValidateObservation(ctx, 2, ocrtypes.AttributedQuery{}, ao(0, encoded), kv, testBlobs))
	_, err = p.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, encoded), ao(1, encoded), ao(2, encoded), ao(3, encoded)}, kv, testBlobs)
	require.NoError(t, err)

	committed := kvChannelDefs(t, kv)
	require.Len(t, committed, 3)
	for id, cd := range desired {
		require.JSONEq(t, `{"baseUSDFee":"0.1","expirationWindow":86400,"feedID":"`+fmt.Sprintf("0x%064x", id)+`","abi":[{"type":"int192","multiplier":"1000000000000000000"}]}`, string(committed[id].Opts))
		require.Equal(t, protocol.CanonicalOpts(cd.ReportFormat, cd.Opts), []byte(committed[id].Opts))
	}
	// The source still writes its own form, which must not read as a change.
	require.Empty(t, vote(3).UpdateChannelDefinitions)

	// Votes and the stored record carry the packed form.
	// A frame without blob handles: the version byte, a zero handle count,
	// then the main proto.
	require.Equal(t, []byte{observationWireVersion, 0}, []byte(encoded[:2]))
	main := &protocol.LLOObservationProto{}
	require.NoError(t, proto.Unmarshal(encoded[2:], main))
	for _, pb := range main.UpdateChannelDefinitions {
		require.Empty(t, pb.Opts)
		require.NotEmpty(t, pb.PackedOpts)
	}
	record, err := kv.Read(keyChannelState)
	require.NoError(t, err)
	raw, err := decodeKVRecord(record, "channel state")
	require.NoError(t, err)
	stored := &protocol.LLOChannelStateProto{}
	require.NoError(t, proto.Unmarshal(raw, stored))
	for _, entry := range stored.ChannelDefinitions {
		require.Empty(t, entry.ChannelDefinition.Opts)
		require.NotEmpty(t, entry.ChannelDefinition.PackedOpts)
	}
}

func Test_PackedOpts_MalformedVoteIsRejected(t *testing.T) {
	main := &protocol.LLOObservationProto{UpdateChannelDefinitions: map[uint32]*protocol.LLOChannelDefinitionProto{
		1: {ReportFormat: uint32(llotypes.ReportFormatEVMABIEncodeUnpacked), PackedOpts: []byte{1, 2, 3}},
	}}
	_, err := observationFromProto(main)
	require.ErrorContains(t, err, "unpack opts")
}

func Test_Golden_PackedChannelState(t *testing.T) {
	defs := llotypes.ChannelDefinitions{1: evmABIChannel(1), 2: evmABIChannel(2)}
	record, err := encodeChannelStateRecord(defs)
	require.NoError(t, err)
	goldenBytes(t, "kv_channel_state_packed.bin", record)

	got, err := decodeChannelState(record)
	require.NoError(t, err)
	for id, cd := range defs {
		cd.Opts = protocol.CanonicalOpts(cd.ReportFormat, cd.Opts)
		require.True(t, cd.Equals(got[id]))
	}
}

func Test_CanonicalOptsMemo(t *testing.T) {
	var memo canonicalOptsMemo
	cd := evmABIChannel(1)
	want := llotypes.ChannelOpts(protocol.CanonicalOpts(cd.ReportFormat, cd.Opts))
	require.NotEqual(t, want, cd.Opts)

	expected := llotypes.ChannelDefinitions{1: cd}
	for range 2 {
		require.Equal(t, want, memo.canonicalOpts(nil, expected)[1].Opts)
	}

	changed := evmABIChannel(2)
	expected[1] = changed
	require.Equal(t, llotypes.ChannelOpts(protocol.CanonicalOpts(changed.ReportFormat, changed.Opts)), memo.canonicalOpts(nil, expected)[1].Opts)

	memo.canonicalOpts(nil, llotypes.ChannelDefinitions{})
	require.Empty(t, memo.m)
}

func Test_CanonicalOpts_ReportFormatChange(t *testing.T) {
	cd := evmABIChannel(1)
	committed := cd
	committed.ReportFormat = llotypes.ReportFormatJSON
	want := llotypes.ChannelOpts(protocol.CanonicalOpts(cd.ReportFormat, cd.Opts))
	require.NotEqual(t, want, cd.Opts)

	var memo canonicalOptsMemo
	got := memo.canonicalOpts(llotypes.ChannelDefinitions{1: committed}, llotypes.ChannelDefinitions{1: cd})
	require.Equal(t, want, got[1].Opts)
}
