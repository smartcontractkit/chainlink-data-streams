package llo

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/shopspring/decimal"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"google.golang.org/protobuf/proto"
)

// precursor is the self-sufficient projection that StateTransition produces and
// Reports consumes. Reports receives no KeyValueStateReader, so everything it
// needs must be here. It is serialized deterministically as LLOPrecursorProto.
type precursor struct {
	LifeCycleStage                  llotypes.LifeCycleStage
	ObservationTimestampNanoseconds uint64
	// ChannelDefinitions are the definitions ChannelState encodes. The wire
	// carries ChannelState only, so a decoded precursor leaves this nil and
	// Reports resolves it through the channel cache (see definitions).
	ChannelDefinitions llotypes.ChannelDefinitions
	// ChannelState is the c/defs record ChannelDefinitions were decoded from,
	// framed as the KV store holds it. Nil encodes ChannelDefinitions instead,
	// which yields the same bytes.
	ChannelState          []byte
	ValidAfterNanoseconds map[llotypes.ChannelID]uint64
	StreamAggregates      protocol.StreamAggregates
	// reported, when not nil, is encoded in place of StreamAggregates.
	// StateTransition sets it to the reportable channels' aggregates (see
	// reportedAggregates), already in the order the encoder writes. Decoding
	// fills StreamAggregates.
	reported []streamAggregate
	// ChannelStateSeqNr is the c/seqnr of the channel-definitions record that
	// ChannelDefinitions came from. It lets Reports tell whether the decoded-opts
	// cache already matches these definitions without walking every channel.
	ChannelStateSeqNr uint64
	// ReportableChannelIDs is the sorted set of channels StateTransition found
	// reportable this round (see isReportable). Reports emits exactly these, and
	// the next round advances validAfter from the same decision, so the two
	// cannot disagree.
	ReportableChannelIDs []llotypes.ChannelID
	// SigningFamilies is the sorted set of signing families that at least 2f+1
	// oracles advertise (see bundleableFamilies). This build signs every
	// report on its own and only carries them, so that its precursors match
	// those of oracles that bundle.
	SigningFamilies []llotypes.ReportFormat
	// RetiredHistoryBackfill maps the channels with a watermark that were
	// history backfills when the instance retired to their targets. Only a
	// retired precursor sets it: the retirement report hands it over, and
	// Reports has no other way to know the channels once retired.
	RetiredHistoryBackfill map[llotypes.ChannelID]llotypes.ChannelID
	// backfillWatermarks maps the round's backfill watermarks to their
	// targets, for the hot state record. It isn't encoded.
	backfillWatermarks map[llotypes.ChannelID]llotypes.ChannelID
}

// encodePrecursor marshals and frames the precursor. libocr digests these
// bytes, so the framing must be deterministic, which encodeFramedPayload is.
func encodePrecursor(p precursor) (ocr3_1types.ReportsPlusPrecursor, error) {
	channelState, raw, err := marshalPrecursor(p)
	if err != nil {
		return nil, err
	}
	return framePrecursor(channelState, raw)
}

// precursorFormat leads every precursor, so a decoder refuses another layout's
// bytes instead of reading its first bytes as this layout's fields. It starts
// at 2 because the layout before it began with its frame's codec, 0 or 1.
const precursorFormat = 2

// framePrecursor writes precursorFormat, the length of the c/defs record as a
// uvarint, the record as the KV store holds it, then the framed rest of the
// precursor. The record is already compressed, and compressing it again with
// the rest would cost most of the frame's time and save nothing.
func framePrecursor(channelState, raw []byte) (ocr3_1types.ReportsPlusPrecursor, error) {
	prefix := binary.AppendUvarint([]byte{precursorFormat}, uint64(len(channelState)))
	head := len(prefix) + len(channelState)
	if head >= ocr3_1types.MaxMaxReportsPlusPrecursorBytes {
		return nil, fmt.Errorf("precursor channel state too large: %d bytes", head)
	}
	framed, err := encodeFramedPayload(raw, precursorCodec, maxDecompressedPrecursorBytes, ocr3_1types.MaxMaxReportsPlusPrecursorBytes-head, "precursor")
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, head+len(framed))
	out = append(out, prefix...)
	out = append(out, channelState...)
	return append(out, framed...), nil
}

// validAfterProtos builds the hot state record's validAfter messages in
// ascending channel order from one backing array. It returns nil for an empty
// map.
func validAfterProtos(validAfter map[llotypes.ChannelID]uint64) []*protocol.LLOChannelIDAndValidAfterNanosecondsProto {
	if len(validAfter) == 0 {
		return nil
	}
	ids := make([]llotypes.ChannelID, 0, len(validAfter))
	for id := range validAfter {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	entries := make([]protocol.LLOChannelIDAndValidAfterNanosecondsProto, len(ids))
	out := make([]*protocol.LLOChannelIDAndValidAfterNanosecondsProto, len(ids))
	for i, id := range ids {
		entries[i].ChannelID = id
		entries[i].ValidAfterNanoseconds = validAfter[id]
		out[i] = &entries[i]
	}
	return out
}

// marshalPrecursor returns the precursor's c/defs record as the KV store
// holds it, and the rest of it serialized deterministically as
// LLOPrecursorProto, before framing.
func marshalPrecursor(p precursor) (channelState, raw []byte, err error) {
	pb := &protocol.LLOPrecursorProto{
		LifeCycleStage:                  string(p.LifeCycleStage),
		ObservationTimestampNanoseconds: p.ObservationTimestampNanoseconds,
		ChannelStateSeqNr:               p.ChannelStateSeqNr,
	}

	channelState = p.ChannelState
	if channelState == nil && len(p.ChannelDefinitions) > 0 {
		if channelState, err = encodeChannelStateRecord(p.ChannelDefinitions); err != nil {
			return nil, nil, err
		}
	}

	pb.ValidAfterChannelIDGaps, pb.ValidAfterDeltas = watermarkColumns(p.ValidAfterNanoseconds, p.ObservationTimestampNanoseconds)
	aggregates := p.reported
	if aggregates == nil {
		aggregates = flattenAggregates(p.StreamAggregates)
	}
	if pb.StreamAggregateColumns, pb.StreamAggregates, err = encodeAggregates(aggregates, p.ObservationTimestampNanoseconds); err != nil {
		return nil, nil, err
	}

	if len(p.ReportableChannelIDs) > 0 {
		pb.ReportableChannelIDs = make([]uint32, 0, len(p.ReportableChannelIDs))
		for _, id := range p.ReportableChannelIDs {
			// A decoded precursor holds its definitions only encoded, and
			// definitions checks them when Reports resolves them.
			if _, ok := p.ChannelDefinitions[id]; !ok && p.ChannelDefinitions != nil {
				return nil, nil, fmt.Errorf("reportable channel %d has no definition", id)
			}
			pb.ReportableChannelIDs = append(pb.ReportableChannelIDs, id)
		}
		slices.Sort(pb.ReportableChannelIDs)
	}

	for _, family := range p.SigningFamilies {
		pb.SigningFamilies = append(pb.SigningFamilies, uint32(family))
	}
	slices.Sort(pb.SigningFamilies)

	pb.RetiredHistoryBackfillChannelIDs = slices.Sorted(maps.Keys(p.RetiredHistoryBackfill))
	for _, id := range pb.RetiredHistoryBackfillChannelIDs {
		pb.RetiredHistoryBackfillTargets = append(pb.RetiredHistoryBackfillTargets, p.RetiredHistoryBackfill[id])
	}

	if raw, err = deterministicMarshal.Marshal(pb); err != nil {
		return nil, nil, fmt.Errorf("marshal precursor: %w", err)
	}
	return channelState, raw, nil
}

// decodePrecursor decodes a precursor this oracle produced, or one fetched from
// a peer that libocr verified against the certified digest and size limit. The
// channel definitions are left encoded in ChannelState: Reports resolves them
// through the channel cache, which in steady state already holds them. They are
// the committed set, so the per-definition stream and opts caps are not applied
// to them: they are admission-only, and rejecting a committed definition would
// fail Reports on every oracle.
func decodePrecursor(b ocr3_1types.ReportsPlusPrecursor) (precursor, error) {
	if len(b) == 0 {
		return precursor{}, errors.New("empty precursor")
	}
	if b[0] != precursorFormat {
		return precursor{}, fmt.Errorf("precursor format %d, want %d", b[0], precursorFormat)
	}
	b = b[1:]
	n, k := binary.Uvarint(b)
	if k <= 0 || n > uint64(len(b)-k) {
		return precursor{}, errors.New("precursor channel state: truncated")
	}
	end := k + int(n) //nolint:gosec // G115 bounded by len(b)
	channelState := b[k:end:end]
	raw, err := decodeFramedPayload(b[end:], maxDecompressedPrecursorBytes, "precursor")
	if err != nil {
		return precursor{}, err
	}
	pb := &protocol.LLOPrecursorProto{}
	if err := proto.Unmarshal(raw, pb); err != nil {
		return precursor{}, fmt.Errorf("unmarshal precursor: %w", err)
	}
	// A precursor from an older or newer format must fail, not decode with
	// its watermarks or aggregates missing.
	if len(pb.ProtoReflect().GetUnknown()) > 0 {
		return precursor{}, errors.New("precursor has fields this version does not know")
	}
	p := precursor{
		LifeCycleStage:                  llotypes.LifeCycleStage(pb.LifeCycleStage),
		ObservationTimestampNanoseconds: pb.ObservationTimestampNanoseconds,
		ChannelStateSeqNr:               pb.ChannelStateSeqNr,
	}
	if n > 0 {
		p.ChannelState = channelState
	}
	if p.ValidAfterNanoseconds, err = decodeWatermarkColumns(pb.ValidAfterChannelIDGaps, pb.ValidAfterDeltas, pb.ObservationTimestampNanoseconds); err != nil {
		return precursor{}, err
	}
	if p.StreamAggregates, err = decodeAggregates(pb.StreamAggregateColumns, pb.StreamAggregates, pb.ObservationTimestampNanoseconds); err != nil {
		return precursor{}, err
	}
	// Every reportable channel must appear once, in ascending order, so Reports
	// emits each at most once. definitions checks that each has a definition.
	// The collections are otherwise left unbounded on purpose: the precursor is
	// certified state, libocr bounds its size, and the promotion round
	// legitimately carries more validAfter entries than channels.
	if len(pb.ReportableChannelIDs) > 0 {
		p.ReportableChannelIDs = make([]llotypes.ChannelID, 0, len(pb.ReportableChannelIDs))
		for i, id := range pb.ReportableChannelIDs {
			if i > 0 && id <= pb.ReportableChannelIDs[i-1] {
				return precursor{}, fmt.Errorf("reportable channel IDs not strictly ascending at index %d", i)
			}
			p.ReportableChannelIDs = append(p.ReportableChannelIDs, id)
		}
	}
	for i, family := range pb.SigningFamilies {
		if i > 0 && family <= pb.SigningFamilies[i-1] {
			return precursor{}, fmt.Errorf("signing families not strictly ascending at index %d", i)
		}
		p.SigningFamilies = append(p.SigningFamilies, llotypes.ReportFormat(family))
	}
	if len(pb.RetiredHistoryBackfillTargets) != len(pb.RetiredHistoryBackfillChannelIDs) {
		return precursor{}, fmt.Errorf("%d retired history backfill channels and %d targets", len(pb.RetiredHistoryBackfillChannelIDs), len(pb.RetiredHistoryBackfillTargets))
	}
	for i, id := range pb.RetiredHistoryBackfillChannelIDs {
		if i > 0 && id <= pb.RetiredHistoryBackfillChannelIDs[i-1] {
			return precursor{}, fmt.Errorf("retired history backfill channel IDs not strictly ascending at index %d", i)
		}
		if _, ok := p.ValidAfterNanoseconds[id]; !ok {
			return precursor{}, fmt.Errorf("retired history backfill channel %d has no watermark", id)
		}
		if p.RetiredHistoryBackfill == nil {
			p.RetiredHistoryBackfill = make(map[llotypes.ChannelID]llotypes.ChannelID, len(pb.RetiredHistoryBackfillChannelIDs))
		}
		p.RetiredHistoryBackfill[id] = pb.RetiredHistoryBackfillTargets[i]
	}
	return p, nil
}

// watermarkColumns returns the watermarks as LLOPrecursorProto carries them:
// the channel IDs as ascending gaps, and each watermark as its difference
// from the one before, the first from base. Watermarks sit close to each
// other and to the round's timestamp, so most deltas take a byte or two.
func watermarkColumns(validAfter map[llotypes.ChannelID]uint64, base uint64) (gaps []uint32, deltas []int64) {
	if len(validAfter) == 0 {
		return nil, nil
	}
	ids := make([]llotypes.ChannelID, 0, len(validAfter))
	for id := range validAfter {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	gaps = make([]uint32, len(ids))
	deltas = make([]int64, len(ids))
	prevID, prev := llotypes.ChannelID(0), base
	for i, id := range ids {
		gaps[i] = id - prevID
		prevID = id
		va := validAfter[id]
		// The reader adds the difference back modulo 2^64, which restores
		// any watermark exactly.
		deltas[i] = int64(va - prev) //nolint:gosec // G115 wraps on purpose
		prev = va
	}
	return gaps, deltas
}

// decodeWatermarkColumns reverses watermarkColumns.
func decodeWatermarkColumns(gaps []uint32, deltas []int64, base uint64) (map[llotypes.ChannelID]uint64, error) {
	if len(gaps) != len(deltas) {
		return nil, fmt.Errorf("precursor watermarks: %d channel IDs for %d watermarks", len(gaps), len(deltas))
	}
	validAfter := make(map[llotypes.ChannelID]uint64, len(gaps))
	id, prev := uint64(0), base
	for i, gap := range gaps {
		if i > 0 && gap == 0 {
			return nil, errors.New("precursor watermarks: channel IDs not strictly ascending")
		}
		id += uint64(gap)
		if id > math.MaxUint32 {
			return nil, errors.New("precursor watermarks: channel ID out of range")
		}
		prev += uint64(deltas[i]) //nolint:gosec // G115 wraps on purpose, see watermarkColumns
		validAfter[llotypes.ChannelID(id)] = prev
	}
	return validAfter, nil
}

// streamAggregate is one value of protocol.StreamAggregates.
type streamAggregate struct {
	aggregator llotypes.Aggregator
	streamID   llotypes.StreamID
	value      protocol.StreamValue
}

// compareStreamAggregates orders by aggregator, then stream: the order of the
// columns.
func compareStreamAggregates(a, b streamAggregate) int {
	if c := cmp.Compare(a.aggregator, b.aggregator); c != 0 {
		return c
	}
	return cmp.Compare(a.streamID, b.streamID)
}

// flattenAggregates lists the aggregates in column order.
func flattenAggregates(aggregates protocol.StreamAggregates) []streamAggregate {
	n := 0
	for _, byAgg := range aggregates {
		n += len(byAgg)
	}
	flat := make([]streamAggregate, 0, n)
	for sid, byAgg := range aggregates {
		for agg, v := range byAgg {
			flat = append(flat, streamAggregate{agg, sid, v})
		}
	}
	slices.SortFunc(flat, compareStreamAggregates)
	return flat
}

// encodeAggregates splits the aggregates, sorted by aggregator and stream
// without repeats, into columns, one entry per aggregator in ascending order,
// and the protos of the values the columns cannot carry exactly (see
// fitsColumns), sorted by stream and aggregator. Column timestamps count from
// base.
func encodeAggregates(aggregates []streamAggregate, base uint64) ([]*protocol.LLOAggregatorColumnsProto, []*protocol.LLOStreamAggregate, error) {
	var out []*protocol.LLOAggregatorColumnsProto
	var rest []*protocol.LLOStreamAggregate
	ids := make([]llotypes.StreamID, 0, len(aggregates))
	vals := make([]protocol.StreamValue, 0, len(aggregates))
	for start := 0; start < len(aggregates); {
		agg := aggregates[start].aggregator
		ids, vals = ids[:0], vals[:0]
		end := start
		for ; end < len(aggregates) && aggregates[end].aggregator == agg; end++ {
			a := aggregates[end]
			if !fitsColumns(a.value) {
				pbSv, err := protocol.StreamValueToProto(a.value)
				if err != nil {
					return nil, nil, fmt.Errorf("stream %d aggregator %v: %w", a.streamID, agg, err)
				}
				rest = append(rest, &protocol.LLOStreamAggregate{StreamID: a.streamID, StreamValue: pbSv, Aggregator: uint32(agg)})
				continue
			}
			ids = append(ids, a.streamID)
			vals = append(vals, a.value)
		}
		start = end
		if len(ids) == 0 {
			continue
		}
		cols, err := buildColumns(ids, vals, base)
		if err != nil {
			return nil, nil, fmt.Errorf("aggregator %v: %w", agg, err)
		}
		out = append(out, &protocol.LLOAggregatorColumnsProto{Aggregator: uint32(agg), Columns: cols})
	}
	slices.SortFunc(rest, func(x, y *protocol.LLOStreamAggregate) int {
		if c := cmp.Compare(x.StreamID, y.StreamID); c != 0 {
			return c
		}
		return cmp.Compare(x.Aggregator, y.Aggregator)
	})
	return out, rest, nil
}

// decodeAggregates reverses encodeAggregates. Each (stream, aggregator) pair
// appears once, in the columns or as a proto, and only a value the columns
// cannot carry may be a proto, so a precursor has one encoding.
func decodeAggregates(columns []*protocol.LLOAggregatorColumnsProto, rest []*protocol.LLOStreamAggregate, base uint64) (protocol.StreamAggregates, error) {
	type decoded struct {
		agg    llotypes.Aggregator
		cols   *decimalColumns
		values protocol.StreamValues
	}
	all := make([]decoded, 0, len(columns))
	total := len(rest)
	for i, c := range columns {
		if c == nil || c.Columns == nil {
			return nil, fmt.Errorf("precursor aggregates: column %d is empty", i)
		}
		if len(c.ProtoReflect().GetUnknown()) > 0 || len(c.Columns.ProtoReflect().GetUnknown()) > 0 {
			return nil, fmt.Errorf("precursor aggregates: column %d has fields this version does not know", i)
		}
		if i > 0 && c.Aggregator <= columns[i-1].Aggregator {
			return nil, fmt.Errorf("precursor aggregates: aggregator %d out of order", c.Aggregator)
		}
		if c.Columns.CycleStartSeqNr != 0 || c.Columns.ObservedTimestampNanoseconds != 0 {
			return nil, fmt.Errorf("precursor aggregates: aggregator %d sets a blob header field", c.Aggregator)
		}
		// The precursor is certified and libocr limits its size, so the
		// column length needs no limit of its own. Typed decoding skips a map
		// entry per value.
		values, cols, err := decodeColumns(c.Columns, base, true, math.MaxInt)
		if err != nil {
			return nil, fmt.Errorf("precursor aggregates for aggregator %d: %w", c.Aggregator, err)
		}
		n := len(values)
		if cols != nil {
			n = len(cols.ids) + len(cols.rest)
		}
		if n == 0 {
			return nil, fmt.Errorf("precursor aggregates: aggregator %d has no values", c.Aggregator)
		}
		total += n
		all = append(all, decoded{llotypes.Aggregator(c.Aggregator), cols, values})
	}

	// Nearly every stream has one aggregator, so the total sizes the outer
	// map closely enough.
	out := make(protocol.StreamAggregates, total)
	put := func(sid llotypes.StreamID, agg llotypes.Aggregator, v protocol.StreamValue) {
		byAgg := out[sid]
		if byAgg == nil {
			byAgg = make(map[llotypes.Aggregator]protocol.StreamValue, 1)
			out[sid] = byAgg
		}
		byAgg[agg] = v
	}
	for _, d := range all {
		if d.cols == nil {
			for sid, v := range d.values {
				put(sid, d.agg, v)
			}
			continue
		}
		decs := make([]protocol.Decimal, len(d.cols.ids))
		for i, sid := range d.cols.ids {
			decs[i] = protocol.Decimal(decimal.New(d.cols.coef[i], d.cols.exp[i]))
			put(sid, d.agg, &decs[i])
		}
		for sid, v := range d.cols.rest {
			put(sid, d.agg, v)
		}
	}
	for i, sa := range rest {
		if sa == nil {
			return nil, fmt.Errorf("precursor aggregates: proto %d is empty", i)
		}
		if len(sa.ProtoReflect().GetUnknown()) > 0 {
			return nil, fmt.Errorf("precursor aggregates: proto %d has fields this version does not know", i)
		}
		if i > 0 {
			prev := rest[i-1]
			if sa.StreamID < prev.StreamID || (sa.StreamID == prev.StreamID && sa.Aggregator <= prev.Aggregator) {
				return nil, fmt.Errorf("precursor aggregates: protos not strictly ascending at index %d", i)
			}
		}
		agg := llotypes.Aggregator(sa.Aggregator)
		if _, dup := out[sa.StreamID][agg]; dup {
			return nil, fmt.Errorf("precursor aggregates: stream %d aggregator %v both in the columns and as a proto", sa.StreamID, agg)
		}
		sv, err := protocol.UnmarshalProtoStreamValue(sa.StreamValue)
		if err != nil {
			return nil, fmt.Errorf("stream %d: %w", sa.StreamID, err)
		}
		if fitsColumns(sv) {
			return nil, fmt.Errorf("precursor aggregates: stream %d aggregator %v is a proto but fits the columns", sa.StreamID, agg)
		}
		put(sa.StreamID, agg, sv)
	}
	return out, nil
}

// fitsColumns reports whether the columns carry v exactly. buildColumns
// rejects a decimal outside the observed decimal limits, which a calculated
// aggregate can exceed, and writes a negative zero as zero. A faulty oracle
// can send a negative zero in a proto blob and a median can pick it (see
// int64Coefficient). Those values travel as protos instead.
func fitsColumns(v protocol.StreamValue) bool {
	switch v := v.(type) {
	case *protocol.Decimal:
		return v != nil && fitsColumnsDecimal(v.Decimal())
	case *protocol.Quote:
		return v != nil && fitsColumnsDecimal(v.Bid) && fitsColumnsDecimal(v.Benchmark) && fitsColumnsDecimal(v.Ask)
	case *protocol.TimestampedStreamValue:
		if v == nil {
			return false
		}
		d, ok := v.StreamValue.(*protocol.Decimal)
		return ok && d != nil && fitsColumnsDecimal(d.Decimal())
	}
	return false
}

func fitsColumnsDecimal(d decimal.Decimal) bool {
	c := d.Coefficient()
	if protocol.CheckObservedDecimalParts(int64(d.Exponent()), c.BitLen()) != nil {
		return false
	}
	if c.IsInt64() {
		_, ok := int64Coefficient(d)
		return ok
	}
	return true
}

// definitions resolves the precursor's channel definitions through cache,
// decoding ChannelState only on a miss, and sets ChannelDefinitions to them.
// The generation for ChannelStateSeqNr is a pure function of that sequence
// number, so a hit serves the same definitions ChannelState decodes to. The
// returned generation carries the opts decoded from exactly these definitions.
func (o *precursor) definitions(cache *protocol.ChannelCache) (*protocol.ChannelGeneration, error) {
	gen, err := cache.Load(o.ChannelStateSeqNr, func() ([]byte, error) { return o.ChannelState, nil }, decodeChannelState)
	if err != nil {
		return nil, fmt.Errorf("error loading channel generation: %w", err)
	}
	defs := gen.Definitions()
	for _, id := range o.ReportableChannelIDs {
		if _, ok := defs[id]; !ok {
			return nil, fmt.Errorf("reportable channel %d has no definition", id)
		}
	}
	o.ChannelDefinitions = defs
	return gen, nil
}

// reportedAggregates returns the aggregates the reportable channels report,
// which is all Reports reads from StreamAggregates, in the order
// encodeAggregates takes them. Backfill reports carry their values in the
// backfill opts.
func (o precursor) reportedAggregates(optsCache *protocol.OptsCache) []streamAggregate {
	reported := make([]streamAggregate, 0, len(o.ReportableChannelIDs))
	for _, cid := range o.ReportableChannelIDs {
		cd := o.ChannelDefinitions[cid]
		if cd.ReportFormat == llotypes.ReportFormatHistoryBackfill {
			continue
		}
		// isReportable derived the same streams, so this does not fail for a
		// reportable channel.
		streams, err := protocol.EffectiveStreams(optsCache, cd, cid)
		if err != nil {
			continue
		}
		for _, strm := range streams {
			reported = append(reported, streamAggregate{strm.Aggregator, strm.StreamID, o.StreamAggregates[strm.StreamID][strm.Aggregator]})
		}
	}
	slices.SortFunc(reported, compareStreamAggregates)
	// Channels that share a stream report the same value.
	return slices.CompactFunc(reported, func(a, b streamAggregate) bool { return compareStreamAggregates(a, b) == 0 })
}
