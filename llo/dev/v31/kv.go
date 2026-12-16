package llo

import (
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"sort"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	"github.com/smartcontractkit/libocr/commontypes"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	"google.golang.org/protobuf/proto"
)

// KeyValueState key schema. State is split by write frequency so that a round
// touches a small, constant number of keys regardless of how many channels and
// streams exist.
//
//	c/lifecycle -> lifecycle stage string bytes (rarely written)
//	c/defs      -> LLOChannelStateProto: every live channel definition
//	               (written only when the definitions change)
//	c/seqnr     -> uint64 BE seqNr of the last c/defs write
//	c/codecs    -> LLOCodecSupportProto: the report formats each oracle last
//	               advertised a codec for (written only when some oracle's
//	               advertised set changes)
//	r/agg       -> LLOHotStateProto: observation timestamp, validAfter
//	               watermarks, per-channel reportability, and carry-forward
//	               timestamped aggregates (written every round)
//	hh/<streamID BE><aggregator BE>          -> deterministic LLOStreamHistoryHeaderProto (history window index)
//	hc/<streamID BE><aggregator BE><slot BE> -> deterministic LLOStreamHistoryChunkProto (one ring slot of records)
//	hidx        -> concatenated (uint32 BE streamID, uint32 BE aggregator) pairs,
//	               sorted (the history index)
//	hv          -> 1 byte: history layout version
//
// The proto records (c/defs, c/codecs, r/agg, hh/, hc/) are framed like blobs
// and the precursor: a codec byte followed by the proto, zstd-compressed
// whenever that shrinks it (see payloadcodec.go). The remaining keys hold a few
// fixed-width bytes that compression cannot shrink, so they stay raw.
//
// c/seqnr lets readers cache the decoded c/defs in memory across rounds and
// re-read it only when the stored sequence number differs from the cached one
// (see protocol.ChannelCache).
//
// History is stored as a chunked ring rather than one blob per pair: a slot
// holds MaxHistoryChunkRecords records, and a round rewrites only the newest
// one. That makes the per-round write cost a function of the chunk size instead
// of the window depth (~2 KiB rather than ~60 KiB for a full quote window), at
// a read cost of depth/chunkSize point reads instead of one. See
// protocol.RingWindow.
var (
	keyLifecycle    = []byte("c/lifecycle")
	keyChannelState = []byte("c/defs")
	keyChannelSeqNr = []byte("c/seqnr")
	keyCodecSupport = []byte("c/codecs")
	keyHotState     = []byte("r/agg")

	keyHistoryIndex   = []byte("hidx")
	keyHistoryVersion = []byte("hv")

	prefixHistoryHead  = []byte("hh/")
	prefixHistoryChunk = []byte("hc/")
)

// historyLayoutVersion is the schema version of the history keys. A stored
// value other than this one means the layout changed and every window must be
// dropped and re-warmed.
//
// v31 lives under llo/dev and carries no compatibility promise, so a layout
// change is handled by resetting rather than by a dual-read shim — cheap now,
// expensive after graduation.
const historyLayoutVersion byte = 1

// deterministicMarshal marshals a proto message deterministically. All KV
// values and the precursor rely on this for cross-oracle agreement.
var deterministicMarshal = proto.MarshalOptions{Deterministic: true}

func beU64(v uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, v)
	return b
}

func beU32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

// writeKVRecord frames a marshaled proto record and writes it under key.
func writeKVRecord(w ocr3_1types.KeyValueStateReadWriter, key, raw []byte, what string) error {
	b, err := encodeKVRecord(raw, what)
	if err != nil {
		return err
	}
	return w.Write(key, b)
}

// readKVRecord reads and unframes the proto record under key. It returns nil
// when the key is absent.
func readKVRecord(r ocr3_1types.KeyValueStateReader, key []byte, what string) ([]byte, error) {
	b, err := r.Read(key)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	if len(b) == 0 {
		return nil, nil
	}
	return decodeKVRecord(b, what)
}

func historyHeaderKey(streamID llotypes.StreamID, agg llotypes.Aggregator) []byte {
	k := append([]byte{}, prefixHistoryHead...)
	k = append(k, beU32(streamID)...)
	return append(k, beU32(uint32(agg))...)
}

func historyChunkKey(streamID llotypes.StreamID, agg llotypes.Aggregator, slot uint32) []byte {
	k := append([]byte{}, prefixHistoryChunk...)
	k = append(k, beU32(streamID)...)
	k = append(k, beU32(uint32(agg))...)
	return append(k, beU32(slot)...)
}

// kvState is the in-memory projection of the replicated KeyValueState for a
// single round. It is loaded from the reader at the start of the round and
// mutations are flushed back through the writer.
type kvState struct {
	lifeCycleStage         llotypes.LifeCycleStage
	observationTimestampNs uint64
	// channelDefinitions is owned by a protocol.ChannelGeneration and is shared
	// with other concurrently-running rounds: treat it as read-only. Callers
	// that mutate must clone first (see cloneChannelDefinitions).
	channelDefinitions llotypes.ChannelDefinitions
	// opts holds the decoded channel opts of the same generation as
	// channelDefinitions. Binding the two together is what stops a
	// concurrently-running round from swapping decoded opts out from under this
	// one; always read opts from here rather than from plugin-wide state.
	opts *protocol.OptsCache
	// channelState is the encoded c/defs record channelDefinitions were decoded
	// from, owned by the same generation. The precursor carries it as is.
	channelState []byte
	// codecSupport[oracleID] is the report formats that oracle last advertised
	// a codec for. See writeCodecSupport for why it is remembered per oracle
	// instead of being counted per round.
	codecSupport map[commontypes.OracleID]map[llotypes.ReportFormat]struct{}
	// channelStateSeqNr is the seqNr at which channelDefinitions were written.
	channelStateSeqNr     uint64
	validAfterNanoseconds map[llotypes.ChannelID]uint64
	// reportedLastRound[cid] is the persisted reportability decision from the
	// previous round's StateTransition. It bakes in every reportability check
	// (min-interval, seconds-resolution, nil stream values), so the current
	// round can advance validAfter faithfully without re-deriving it from
	// aggregates that are not persisted.
	reportedLastRound map[llotypes.ChannelID]bool
	// reportedBackfill[cid] is the timestamp of the row the history-backfill
	// channel cid reported in the previous round. Nil when the record predates
	// the field.
	reportedBackfill map[llotypes.ChannelID]uint64
	// backfillWatermarks maps the channels whose watermark is a history
	// backfill's to their targets (see
	// LLOHotStateProto.historyBackfillChannelIDs). Nil when the record
	// predates them.
	backfillWatermarks map[llotypes.ChannelID]llotypes.ChannelID
	// carryForward holds the timestamped aggregates that survive across rounds
	// (newer-wins monotonicity). Regular aggregates are recomputed fresh every
	// round and are never persisted.
	carryForward map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue
	// recentAgreedTimestamps holds the agreed observation timestamps of the
	// rounds up to and including the one that wrote the record, oldest first.
	// See appendAgreedTimestamp.
	recentAgreedTimestamps []uint64
}

// loadKVState reconstructs the full state from the replicated store, including
// the hot (per-round) record. A fresh protocol instance (empty store) yields a
// zero-valued kvState.
//
// cache may be nil, in which case the channel definitions are always re-read
// and decoded.
func loadKVState(r ocr3_1types.KeyValueStateReader, cache *protocol.ChannelCache, lggr logger.Logger) (*kvState, error) {
	s, err := loadColdKVState(r, cache)
	if err != nil {
		return nil, err
	}
	if err := readHotState(r, s, lggr); err != nil {
		return nil, err
	}
	return s, nil
}

// loadColdKVState reconstructs only the rarely-written part of the state: the
// lifecycle stage and the channel definitions (plus their seqNr). It skips the
// r/agg record entirely, avoiding a read and the per-stream decode of the
// carry-forward aggregates.
//
// Callers that only inspect lifeCycleStage / channelDefinitions (Observation,
// ValidateObservation) should use this; the hot fields are left zero-valued.
// StateTransition needs the hot state and must use loadKVState.
func loadColdKVState(r ocr3_1types.KeyValueStateReader, cache *protocol.ChannelCache) (*kvState, error) {
	s := &kvState{
		channelDefinitions:    llotypes.ChannelDefinitions{},
		codecSupport:          map[commontypes.OracleID]map[llotypes.ReportFormat]struct{}{},
		validAfterNanoseconds: map[llotypes.ChannelID]uint64{},
		reportedLastRound:     map[llotypes.ChannelID]bool{},
		carryForward:          map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue{},
	}

	stage, err := readLifecycle(r)
	if err != nil {
		return nil, err
	}
	s.lifeCycleStage = stage

	seqNrBytes, err := r.Read(keyChannelSeqNr)
	if err != nil {
		return nil, fmt.Errorf("read channel seqNr: %w", err)
	}
	if len(seqNrBytes) == 8 {
		s.channelStateSeqNr = binary.BigEndian.Uint64(seqNrBytes)
	}

	gen, err := cache.Load(s.channelStateSeqNr, func() ([]byte, error) {
		b, err := r.Read(keyChannelState)
		if err != nil {
			return nil, fmt.Errorf("read channel state: %w", err)
		}
		return b, nil
	}, decodeChannelState)
	if err != nil {
		return nil, err
	}
	s.channelDefinitions = gen.Definitions()
	s.opts = gen.Opts()
	s.channelState = gen.Record()

	support, err := readCodecSupport(r)
	if err != nil {
		return nil, err
	}
	s.codecSupport = support

	return s, nil
}

// readCodecSupport reads and decodes the c/codecs record.
func readCodecSupport(r ocr3_1types.KeyValueStateReader) (map[commontypes.OracleID]map[llotypes.ReportFormat]struct{}, error) {
	support := map[commontypes.OracleID]map[llotypes.ReportFormat]struct{}{}
	b, err := readKVRecord(r, keyCodecSupport, "codec support")
	if err != nil {
		return nil, err
	}
	if b == nil {
		return support, nil
	}
	pb := &protocol.LLOCodecSupportProto{}
	if err := proto.Unmarshal(b, pb); err != nil {
		return nil, fmt.Errorf("unmarshal codec support: %w", err)
	}
	if len(pb.Oracles) > ocrtypes.MaxOracles {
		return nil, fmt.Errorf("codec support names too many oracles: %d (max %d)", len(pb.Oracles), ocrtypes.MaxOracles)
	}
	for _, entry := range pb.Oracles {
		if len(entry.ReportFormats) > protocol.MaxObservationSupportedReportFormatsLength {
			return nil, fmt.Errorf("oracle %d advertises too many report formats: %d (max %d)", entry.OracleID, len(entry.ReportFormats), protocol.MaxObservationSupportedReportFormatsLength)
		}
		formats := make(map[llotypes.ReportFormat]struct{}, len(entry.ReportFormats))
		for _, f := range entry.ReportFormats {
			formats[llotypes.ReportFormat(f)] = struct{}{}
		}
		support[commontypes.OracleID(entry.OracleID)] = formats
	}
	return support, nil
}

// writeCodecSupport persists the report formats each oracle last advertised a
// codec for.
//
// Support is remembered per oracle rather than counted per round because the
// observation quorum can be as small as 2f+1. A count taken from one such round
// can never exceed 2f+1, so the supporter threshold reportability would demand
// that every observation in a minimal quorum advertise the format.
func writeCodecSupport(w ocr3_1types.KeyValueStateReadWriter, support map[commontypes.OracleID]map[llotypes.ReportFormat]struct{}) error {
	pb := &protocol.LLOCodecSupportProto{
		Oracles: make([]*protocol.LLOOracleCodecSupportProto, 0, len(support)),
	}
	for oracleID, formats := range support {
		encoded := make([]uint32, 0, len(formats))
		for f := range formats {
			encoded = append(encoded, uint32(f))
		}
		sort.Slice(encoded, func(i, j int) bool { return encoded[i] < encoded[j] })
		pb.Oracles = append(pb.Oracles, &protocol.LLOOracleCodecSupportProto{
			OracleID:      uint32(oracleID),
			ReportFormats: encoded,
		})
	}
	sort.Slice(pb.Oracles, func(i, j int) bool { return pb.Oracles[i].OracleID < pb.Oracles[j].OracleID })
	b, err := deterministicMarshal.Marshal(pb)
	if err != nil {
		return fmt.Errorf("marshal codec support: %w", err)
	}
	return writeKVRecord(w, keyCodecSupport, b, "codec support")
}

// readChannelState reads and decodes the c/defs record.
//
// Unlike decodeHistoryIndex it applies no count cap. The record is this
// plugin's own committed state, written only by StateTransition from verified
// definitions, whose count is capped at MaxOutcomeChannelDefinitionsLength.
// libocr bounds the record to MaxMaxKeyValueValueBytes, which bounds what the
// decode can allocate. A peer cannot inject records, and every oracle reads
// the same bytes.
func readChannelState(r ocr3_1types.KeyValueStateReader) (llotypes.ChannelDefinitions, error) {
	b, err := r.Read(keyChannelState)
	if err != nil {
		return nil, fmt.Errorf("read channel state: %w", err)
	}
	return decodeChannelState(b)
}

// decodeChannelState decodes a c/defs record as the KV store holds it, framed.
// The KeyValueState read and Reports both decode through it, so a record
// decodes the same wherever it comes from.
func decodeChannelState(framed []byte) (llotypes.ChannelDefinitions, error) {
	defs := llotypes.ChannelDefinitions{}
	if len(framed) == 0 {
		return defs, nil
	}
	b, err := decodeKVRecord(framed, "channel state")
	if err != nil {
		return nil, err
	}
	pb := &protocol.LLOChannelStateProto{}
	if err := proto.Unmarshal(b, pb); err != nil {
		return nil, fmt.Errorf("unmarshal channel state: %w", err)
	}
	for _, entry := range pb.ChannelDefinitions {
		if entry.ChannelDefinition == nil {
			return nil, fmt.Errorf("nil channel definition for channel %d", entry.ChannelID)
		}
		cd, err := protocol.ChannelDefinitionFromPackedProto(entry.ChannelDefinition)
		if err != nil {
			return nil, fmt.Errorf("channel %d: %w", entry.ChannelID, err)
		}
		defs[entry.ChannelID] = cd
	}
	return defs, nil
}

// readHotState reads and decodes the r/agg record into s. Counts are not
// capped, for the same reasons as in readChannelState: writeHotState truncates
// aggregates to MaxPersistedAggregates, channels are capped by verification,
// and the record is bounded in bytes.
func readHotState(r ocr3_1types.KeyValueStateReader, s *kvState, lggr logger.Logger) error {
	b, err := readKVRecord(r, keyHotState, "hot state")
	if err != nil {
		return err
	}
	if b == nil {
		return nil
	}
	pb := &protocol.LLOHotStateProto{}
	if err := proto.Unmarshal(b, pb); err != nil {
		return fmt.Errorf("unmarshal hot state: %w", err)
	}
	s.observationTimestampNs = pb.ObservationTimestampNanoseconds
	s.recentAgreedTimestamps = pb.RecentAgreedTimestampsNanoseconds
	for _, va := range pb.ValidAfterNanoseconds {
		s.validAfterNanoseconds[va.ChannelID] = va.ValidAfterNanoseconds
	}
	for _, cid := range pb.ReportableChannelIDs {
		s.reportedLastRound[cid] = true
	}
	if s.backfillWatermarks, err = backfillWatermarkTargets(pb); err != nil {
		return err
	}
	if len(pb.ReportedBackfillNanoseconds) > 0 {
		s.reportedBackfill = make(map[llotypes.ChannelID]uint64, len(pb.ReportedBackfillNanoseconds))
		for _, rb := range pb.ReportedBackfillNanoseconds {
			s.reportedBackfill[rb.ChannelID] = rb.ValidAfterNanoseconds
		}
	}
	for _, sa := range pb.StreamAggregates {
		sv, err := protocol.UnmarshalProtoStreamValue(sa.StreamValue)
		if err != nil {
			return fmt.Errorf("unmarshal carry-forward aggregate for stream %d: %w", sa.StreamID, err)
		}
		agg := llotypes.Aggregator(sa.Aggregator)
		tsv, ok := sv.(*protocol.TimestampedStreamValue)
		if !ok {
			// writeHotState only persists timestamped values. Skip anything else
			// rather than fail: the record is replicated, so an error would halt
			// every node on the same state.
			lggr.Errorw("Discarding non-timestamped carry-forward aggregate from hot state",
				"streamID", sa.StreamID,
				"aggregator", agg,
				"type", fmt.Sprintf("%T", sv),
			)
			continue
		}
		if s.carryForward[sa.StreamID] == nil {
			s.carryForward[sa.StreamID] = map[llotypes.Aggregator]*protocol.TimestampedStreamValue{}
		}
		s.carryForward[sa.StreamID][agg] = tsv
	}
	return nil
}

// readLifecycle reads the persisted lifecycle stage.
func readLifecycle(r ocr3_1types.KeyValueStateReader) (llotypes.LifeCycleStage, error) {
	lc, err := r.Read(keyLifecycle)
	if err != nil {
		return "", fmt.Errorf("read lifecycle: %w", err)
	}
	return llotypes.LifeCycleStage(lc), nil
}

// readValidAfter reads only the validAfter watermarks from the r/agg record.
// It leaves the carry-forward aggregates encoded, which a retired round never
// reads.
func readValidAfter(r ocr3_1types.KeyValueStateReader) (map[llotypes.ChannelID]uint64, map[llotypes.ChannelID]llotypes.ChannelID, error) {
	validAfter := map[llotypes.ChannelID]uint64{}
	b, err := readKVRecord(r, keyHotState, "hot state")
	if err != nil || b == nil {
		return validAfter, nil, err
	}
	pb := &protocol.LLOHotStateProto{}
	if err := proto.Unmarshal(b, pb); err != nil {
		return nil, nil, fmt.Errorf("unmarshal hot state: %w", err)
	}
	for _, va := range pb.ValidAfterNanoseconds {
		validAfter[va.ChannelID] = va.ValidAfterNanoseconds
	}
	backfills, err := backfillWatermarkTargets(pb)
	if err != nil {
		return nil, nil, err
	}
	return validAfter, backfills, nil
}

// backfillWatermarkTargets returns the record's backfill watermarks with
// their targets, nil for a record that predates them.
func backfillWatermarkTargets(pb *protocol.LLOHotStateProto) (map[llotypes.ChannelID]llotypes.ChannelID, error) {
	if !pb.WatermarkKinds {
		return nil, nil
	}
	if len(pb.HistoryBackfillTargets) != len(pb.HistoryBackfillChannelIDs) {
		return nil, fmt.Errorf("hot state has %d history backfill watermarks and %d targets", len(pb.HistoryBackfillChannelIDs), len(pb.HistoryBackfillTargets))
	}
	targets := make(map[llotypes.ChannelID]llotypes.ChannelID, len(pb.HistoryBackfillChannelIDs))
	for i, id := range pb.HistoryBackfillChannelIDs {
		targets[id] = pb.HistoryBackfillTargets[i]
	}
	return targets, nil
}

// writeLifecycle persists the lifecycle stage.
func writeLifecycle(w ocr3_1types.KeyValueStateReadWriter, stage llotypes.LifeCycleStage) error {
	return w.Write(keyLifecycle, []byte(stage))
}

// writeChannelState persists the full set of channel definitions along with the
// sequence number of this write. Call it only when the definitions actually
// changed, so that readers can keep serving their in-memory copy.
func writeChannelState(w ocr3_1types.KeyValueStateReadWriter, seqNr uint64, defs llotypes.ChannelDefinitions) error {
	b, err := encodeChannelStateRecord(defs)
	if err != nil {
		return err
	}
	if err := w.Write(keyChannelState, b); err != nil {
		return err
	}
	return w.Write(keyChannelSeqNr, beU64(seqNr))
}

// encodeChannelStateRecord encodes the definitions as the KV store holds the
// c/defs record, framed. Precursors carry the same bytes.
func encodeChannelStateRecord(defs llotypes.ChannelDefinitions) ([]byte, error) {
	b, err := encodeChannelState(defs)
	if err != nil {
		return nil, err
	}
	return encodeKVRecord(b, "channel state")
}

// encodeChannelState encodes the definitions as a c/defs record.
func encodeChannelState(defs llotypes.ChannelDefinitions) ([]byte, error) {
	pb := &protocol.LLOChannelStateProto{
		ChannelDefinitions: make([]*protocol.LLOChannelIDAndDefinitionProto, 0, len(defs)),
	}
	for id, cd := range defs {
		pb.ChannelDefinitions = append(pb.ChannelDefinitions, &protocol.LLOChannelIDAndDefinitionProto{
			ChannelID:         id,
			ChannelDefinition: protocol.ChannelDefinitionToPackedProto(cd),
		})
	}
	sort.Slice(pb.ChannelDefinitions, func(i, j int) bool {
		return pb.ChannelDefinitions[i].ChannelID < pb.ChannelDefinitions[j].ChannelID
	})
	b, err := deterministicMarshal.Marshal(pb)
	if err != nil {
		return nil, fmt.Errorf("marshal channel state: %w", err)
	}
	return b, nil
}

// writeHotState persists the per-round state: observation timestamp, validAfter
// watermarks, reportability decisions, the rows backfill channels reported,
// carry-forward timestamped aggregates and the recent agreed timestamps window.
// It is written every round. reportable must be strictly ascending, as
// precursor.ReportableChannelIDs is.
func writeHotState(
	w ocr3_1types.KeyValueStateReadWriter,
	observationTimestampNs uint64,
	validAfterNanoseconds map[llotypes.ChannelID]uint64,
	backfillWatermarks map[llotypes.ChannelID]llotypes.ChannelID,
	reportable []llotypes.ChannelID,
	reportedBackfill map[llotypes.ChannelID]uint64,
	carryForward map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue,
	recentAgreedTimestamps []uint64,
	lggr logger.Logger,
) error {
	b, err := encodeHotState(observationTimestampNs, validAfterNanoseconds, backfillWatermarks, reportable, reportedBackfill, carryForward, recentAgreedTimestamps, lggr)
	if err != nil {
		return err
	}
	return writeKVRecord(w, keyHotState, b, "hot state")
}

// encodeHotState marshals the hot state record. As marshalPrecursor does, it
// builds each repeated field in ascending key order from one backing array
// instead of allocating messages one by one and sorting them. It copies
// reportable as given, so every oracle writes the same bytes only if the
// caller passes it strictly ascending.
func encodeHotState(
	observationTimestampNs uint64,
	validAfterNanoseconds map[llotypes.ChannelID]uint64,
	backfillWatermarks map[llotypes.ChannelID]llotypes.ChannelID,
	reportable []llotypes.ChannelID,
	reportedBackfill map[llotypes.ChannelID]uint64,
	carryForward map[llotypes.StreamID]map[llotypes.Aggregator]*protocol.TimestampedStreamValue,
	recentAgreedTimestamps []uint64,
	lggr logger.Logger,
) ([]byte, error) {
	pb := &protocol.LLOHotStateProto{
		ObservationTimestampNanoseconds:   observationTimestampNs,
		ValidAfterNanoseconds:             validAfterProtos(validAfterNanoseconds),
		RecentAgreedTimestampsNanoseconds: recentAgreedTimestamps,
		ReportableChannelIDs:              reportable,
		// Empty in a round no backfill channel reports, so such a record has
		// the bytes it had before the field existed.
		ReportedBackfillNanoseconds: validAfterProtos(reportedBackfill),
		HistoryBackfillChannelIDs:   slices.Sorted(maps.Keys(backfillWatermarks)),
		WatermarkKinds:              true,
	}
	for _, id := range pb.HistoryBackfillChannelIDs {
		pb.HistoryBackfillTargets = append(pb.HistoryBackfillTargets, backfillWatermarks[id])
	}

	if len(carryForward) > 0 {
		sids := make([]llotypes.StreamID, 0, len(carryForward))
		total := 0
		for sid, aggregates := range carryForward {
			sids = append(sids, sid)
			total += len(aggregates)
		}
		slices.Sort(sids)
		// Truncation happens while building, after ordering, so that every
		// oracle keeps the same pairs. The (streamID, aggregator) order is
		// total, and this is the only place the whole set is known. Pairs past
		// the limit are counted but never marshaled, so a value that would not
		// marshal cannot fail a round that drops it. See MaxPersistedAggregates.
		capacity := min(total, protocol.MaxPersistedAggregates)
		entries := make([]protocol.LLOStreamAggregate, capacity)
		values := make([]protocol.LLOStreamValue, capacity)
		pb.StreamAggregates = make([]*protocol.LLOStreamAggregate, 0, capacity)
		aggs := make([]llotypes.Aggregator, 0, 4)
		dropped := 0
		for _, sid := range sids {
			aggregates := carryForward[sid]
			aggs = aggs[:0]
			for agg, tsv := range aggregates {
				if tsv != nil {
					aggs = append(aggs, agg)
				}
			}
			if room := protocol.MaxPersistedAggregates - len(pb.StreamAggregates); len(aggs) > room {
				dropped += len(aggs) - room
				if room == 0 {
					continue
				}
			}
			slices.Sort(aggs)
			for _, agg := range aggs {
				if len(pb.StreamAggregates) == protocol.MaxPersistedAggregates {
					break
				}
				tsv := aggregates[agg]
				value, err := tsv.MarshalBinary()
				if err != nil {
					return nil, fmt.Errorf("marshal carry-forward aggregate for stream %d aggregator %v: %w", sid, agg, err)
				}
				i := len(pb.StreamAggregates)
				values[i].Type, values[i].Value = tsv.Type(), value
				entries[i].StreamID, entries[i].StreamValue, entries[i].Aggregator = sid, &values[i], uint32(agg)
				pb.StreamAggregates = append(pb.StreamAggregates, &entries[i])
			}
		}
		if dropped > 0 {
			lggr.Errorw("Too many carry-forward aggregates to persist; dropping the highest (streamID, aggregator) pairs",
				"dropped", dropped,
				"maxPersistedAggregates", protocol.MaxPersistedAggregates,
			)
		}
	}

	b, err := deterministicMarshal.Marshal(pb)
	if err != nil {
		return nil, fmt.Errorf("marshal hot state: %w", err)
	}
	return b, nil
}

// histKey identifies one history window. The aggregator is part of the identity
// because the same stream can be aggregated differently by different channels,
// and mixing those series would be silently wrong.
type histKey struct {
	streamID   llotypes.StreamID
	aggregator llotypes.Aggregator
}

// readHistoryHeader returns the stored header for a pair, or nil if none is
// stored.
//
// Decode failures are returned wrapped in protocol.ErrCorruptStreamHistory so
// callers can tell untrusted stored state apart from an actual read failure:
// the first is discarded and re-warmed, the second fails the round.
func readHistoryHeader(r ocr3_1types.KeyValueStateReader, sid llotypes.StreamID, agg llotypes.Aggregator) (*protocol.StreamHistoryHeader, error) {
	b, err := r.Read(historyHeaderKey(sid, agg))
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, nil
	}
	raw, err := decodeKVRecord(b, "history header")
	if err != nil {
		return nil, fmt.Errorf("read history header for stream %d aggregator %d: %w: %w", sid, agg, protocol.ErrCorruptStreamHistory, err)
	}
	header, err := protocol.UnmarshalStreamHistoryHeader(raw)
	if err != nil {
		return nil, fmt.Errorf("read history header for stream %d aggregator %d: %w", sid, agg, err)
	}
	return header, nil
}

// writeHistoryHeader persists a history header deterministically, returning the
// number of framed bytes written for telemetry.
func writeHistoryHeader(w ocr3_1types.KeyValueStateReadWriter, sid llotypes.StreamID, agg llotypes.Aggregator, header *protocol.StreamHistoryHeader) (int, error) {
	b, err := header.MarshalBinary()
	if err != nil {
		return 0, fmt.Errorf("marshal history header for stream %d aggregator %d: %w", sid, agg, err)
	}
	if b, err = encodeKVRecord(b, "history header"); err != nil {
		return 0, err
	}
	return len(b), w.Write(historyHeaderKey(sid, agg), b)
}

// deleteHistoryHeader removes a history header.
func deleteHistoryHeader(w ocr3_1types.KeyValueStateReadWriter, sid llotypes.StreamID, agg llotypes.Aggregator) error {
	return w.Delete(historyHeaderKey(sid, agg))
}

// readHistoryChunk returns the chunk stored in a ring slot, or nil if the slot
// is empty. As with the header, a decode failure is corruption rather than a
// read error.
//
// A chunk left behind by an earlier lap of the ring decodes fine here; it is
// rejected when it is matched against the header, which is what makes slot
// reuse safe. See protocol.RingWindow.Provide.
func readHistoryChunk(r ocr3_1types.KeyValueStateReader, sid llotypes.StreamID, agg llotypes.Aggregator, slot uint32) (*protocol.StreamHistoryChunk, error) {
	b, err := r.Read(historyChunkKey(sid, agg, slot))
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, nil
	}
	raw, err := decodeKVRecord(b, "history chunk")
	if err != nil {
		return nil, fmt.Errorf("read history chunk for stream %d aggregator %d slot %d: %w: %w", sid, agg, slot, protocol.ErrCorruptStreamHistory, err)
	}
	chunk, err := protocol.UnmarshalStreamHistoryChunk(raw)
	if err != nil {
		return nil, fmt.Errorf("read history chunk for stream %d aggregator %d slot %d: %w", sid, agg, slot, err)
	}
	return chunk, nil
}

// writeHistoryChunk persists one ring slot deterministically, returning the
// number of framed bytes written for telemetry.
func writeHistoryChunk(w ocr3_1types.KeyValueStateReadWriter, sid llotypes.StreamID, agg llotypes.Aggregator, chunk *protocol.StreamHistoryChunk) (int, error) {
	b, err := chunk.MarshalBinary()
	if err != nil {
		return 0, fmt.Errorf("marshal history chunk for stream %d aggregator %d slot %d: %w", sid, agg, chunk.Slot(), err)
	}
	if b, err = encodeKVRecord(b, "history chunk"); err != nil {
		return 0, err
	}
	return len(b), w.Write(historyChunkKey(sid, agg, chunk.Slot()), b)
}

// deleteHistoryChunk removes one ring slot.
func deleteHistoryChunk(w ocr3_1types.KeyValueStateReadWriter, sid llotypes.StreamID, agg llotypes.Aggregator, slot uint32) error {
	return w.Delete(historyChunkKey(sid, agg, slot))
}

// readHistoryLayoutVersion returns the stored history layout version, or zero
// when nothing has been written yet.
func readHistoryLayoutVersion(r ocr3_1types.KeyValueStateReader) (byte, error) {
	b, err := r.Read(keyHistoryVersion)
	if err != nil {
		return 0, err
	}
	if len(b) != 1 {
		return 0, nil
	}
	return b[0], nil
}

// writeHistoryLayoutVersion records the layout the stored history was written
// with.
func writeHistoryLayoutVersion(w ocr3_1types.KeyValueStateReadWriter) error {
	return w.Write(keyHistoryVersion, []byte{historyLayoutVersion})
}

// readHistoryIndex returns the sorted set of pairs that have history.
//
// The index exists only because the in-round reader offers no range scan: orphan
// cleanup and telemetry need to enumerate history keys. A trailing partial
// entry is ignored rather than failing the round.
func readHistoryIndex(r ocr3_1types.KeyValueStateReader) ([]histKey, error) {
	b, err := r.Read(keyHistoryIndex)
	if err != nil {
		return nil, err
	}
	return decodeHistoryIndex(b)
}

// writeHistoryIndex persists the sorted set of pairs that have history.
func writeHistoryIndex(w ocr3_1types.KeyValueStateReadWriter, keys []histKey) error {
	return w.Write(keyHistoryIndex, encodeHistoryIndex(keys))
}

// decodeHistoryIndex parses the packed (streamID, aggregator) pairs. The writer
// never emits more than MaxHistoryPairs entries — the index is rewritten each
// round from the required set, which is capped there, with orphans dropped in
// the same commit — so a longer index is corruption and is rejected instead of
// sizing an allocation from it.
//
// The rejection fails every StateTransition, as an undecodable c/defs or r/agg
// record does, rather than resetting history. Only a writer bug can produce it,
// and every oracle reads the same bytes, so the DON halts together and loudly
// instead of silently discarding every window.
func decodeHistoryIndex(b []byte) ([]histKey, error) {
	n := len(b) / 8
	if n > protocol.MaxHistoryPairs {
		return nil, fmt.Errorf("history index holds %d pairs, exceeds max %d", n, protocol.MaxHistoryPairs)
	}
	keys := make([]histKey, 0, n)
	for i := 0; i < n; i++ {
		keys = append(keys, histKey{
			streamID:   binary.BigEndian.Uint32(b[i*8:]),
			aggregator: llotypes.Aggregator(binary.BigEndian.Uint32(b[i*8+4:])),
		})
	}
	return keys, nil
}

func encodeHistoryIndex(keys []histKey) []byte {
	sorted := append([]histKey{}, keys...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].streamID != sorted[j].streamID {
			return sorted[i].streamID < sorted[j].streamID
		}
		return sorted[i].aggregator < sorted[j].aggregator
	})
	b := make([]byte, 0, len(sorted)*8)
	for _, k := range sorted {
		b = append(b, beU32(k.streamID)...)
		b = append(b, beU32(uint32(k.aggregator))...)
	}
	return b
}
