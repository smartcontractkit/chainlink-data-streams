package llo

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
)

// Reports generates the (possibly empty) list of reports from a precursor. It
// receives no KeyValueStateReader, so the precursor must be fully self-sufficient.
func (p *Plugin) Reports(ctx context.Context, seqNr uint64, rawPrecursor ocr3_1types.ReportsPlusPrecursor) ([]ocr3types.ReportPlus[llotypes.ReportInfo], error) {
	if seqNr <= 1 {
		return nil, nil
	}

	out, err := decodePrecursor(rawPrecursor)
	if err != nil {
		return nil, fmt.Errorf("error unmarshalling precursor: %w", err)
	}

	if out.LifeCycleStage == protocol.LifeCycleStageRetired {
		// A retired instance reports no channel. Emit only the retirement
		// report, which hands over ValidAfterNanoseconds for a gapless
		// handover. A retired precursor carries no channel state, so this
		// must run before the definitions are resolved.
		retirementReport := protocol.RetirementReport{
			ProtocolVersion:       p.ProtocolVersion,
			ValidAfterNanoseconds: out.ValidAfterNanoseconds,
		}
		encoded, err := p.RetirementReportCodec.Encode(retirementReport)
		if err != nil {
			return nil, fmt.Errorf("error encoding retirement report: %w", err)
		}
		return []ocr3types.ReportPlus[llotypes.ReportInfo]{{
			ReportWithInfo: ocr3types.ReportWithInfo[llotypes.ReportInfo]{
				Report: encoded,
				Info: llotypes.ReportInfo{
					LifeCycleStage: protocol.LifeCycleStageRetired,
					ReportFormat:   llotypes.ReportFormatRetirement,
				},
			},
		}}, nil
	}

	// Resolve the opts generation of the definitions this precursor was built
	// from, so the report codecs can never encode with opts that are ahead of (or
	// behind) the definitions being reported - not when a StateTransition for a
	// later seqNr is running concurrently, and not after a restart, where no
	// StateTransition ran on this node to populate the cache.
	gen, err := out.definitions(p.ChannelCache)
	if err != nil {
		return nil, err
	}
	channelOpts := gen.Opts()

	rwis := []ocr3types.ReportPlus[llotypes.ReportInfo]{}
	// Reports of channels signed as Merkle leaves are collected here and
	// emitted as one bundle per signing family after the loop.
	var bundler merkleBundler

	// StateTransition decided reportability and logged why channels are not
	// reportable. Emit exactly the channels it chose.
	for _, cid := range out.ReportableChannelIDs {
		cd := out.ChannelDefinitions[cid]

		if cd.ReportFormat == llotypes.ReportFormatHistoryBackfill {
			tsNanos, rawTS, opts, skipped, ok := selectBackfillCandidate(out.ChannelDefinitions, out.ValidAfterNanoseconds, out.ObservationTimestampNanoseconds, cid, channelOpts)
			if !ok {
				p.reportNotEmitted(seqNr, cid, cd.ReportFormat, "backfill_selection_failed")
				continue
			}
			if skipped > 0 {
				p.Logger.Errorw("Skipped unemittable backfill rows; the watermark advances past them", "channelID", cid, "skipped", skipped, "selectedTimestampNanoseconds", tsNanos, "stage", "Report", "seqNr", seqNr)
				reportsNotEmittedMetric.WithLabelValues(strconv.FormatUint(uint64(p.DonID), 10), cd.ReportFormat.String(), "backfill_row_unemittable").Add(float64(skipped))
			}
			targetCD, exists := out.ChannelDefinitions[opts.TargetChannelID]
			if !exists {
				p.reportNotEmitted(seqNr, cid, cd.ReportFormat, "backfill_target_missing", "targetChannelID", opts.TargetChannelID)
				continue
			}
			values, err := protocol.BuildBackfillStreamValues(targetCD, opts.Observations[rawTS])
			if err != nil {
				p.reportNotEmitted(seqNr, cid, cd.ReportFormat, "backfill_values_unbuildable", "err", err)
				continue
			}
			resNanos, err := protocol.ReportTimestampResolutionNanos(targetCD)
			if err != nil {
				p.reportNotEmitted(seqNr, cid, cd.ReportFormat, "backfill_resolution_invalid", "err", err)
				continue
			}
			// The backfill report spans one resolution tick ending at the selected observation time.
			validAfter := uint64(0)
			if tsNanos >= resNanos {
				validAfter = tsNanos - resNanos
			}
			report := protocol.Report{
				ConfigDigest:                    p.ConfigDigest,
				SeqNr:                           seqNr,
				ChannelID:                       cid,
				ValidAfterNanoseconds:           validAfter,
				ObservationTimestampNanoseconds: tsNanos,
				Values:                          values,
				Specimen:                        out.LifeCycleStage != protocol.LifeCycleStageProduction,
			}
			// The report is encoded with, and attributed to, the target channel.
			reportForEncode := report
			reportForEncode.ChannelID = opts.TargetChannelID

			codec, exists := p.ReportCodecs[targetCD.ReportFormat]
			if !exists {
				p.reportNotEmitted(seqNr, cid, targetCD.ReportFormat, "codec_missing", "targetChannelID", opts.TargetChannelID)
				continue
			}
			encoded, err := codec.Encode(reportForEncode, targetCD, channelOpts)
			if err != nil {
				p.reportNotEmitted(seqNr, cid, targetCD.ReportFormat, "encode_failed", "targetChannelID", opts.TargetChannelID, "err", err)
				continue
			}
			// The backfill report is signed like the target channel's own
			// reports, so its consumers verify both the same way.
			family, leaf, err := protocol.SigningFamily(targetCD)
			if err != nil {
				p.reportNotEmitted(seqNr, cid, targetCD.ReportFormat, "signing_scheme_unsupported", "targetChannelID", opts.TargetChannelID, "err", err)
				continue
			}
			emitted := func() { p.captureReportTelemetry(reportForEncode, targetCD, targetCD.Streams, out.LifeCycleStage) }
			if leaf && slices.Contains(out.SigningFamilies, family) {
				bundler.add(family, cid, opts.TargetChannelID, targetCD.ReportFormat, encoded, emitted)
				continue
			}
			emitted()
			rwis = append(rwis, ocr3types.ReportPlus[llotypes.ReportInfo]{
				ReportWithInfo: ocr3types.ReportWithInfo[llotypes.ReportInfo]{
					Report: encoded,
					Info: llotypes.ReportInfo{
						LifeCycleStage: out.LifeCycleStage,
						ReportFormat:   targetCD.ReportFormat,
					},
				},
			})
			continue
		}

		// The streams a channel reports are derived, not read off the
		// definition: calculated streams live in the channel's opts and are
		// appended here, in declaration order, as the trailing values the codec
		// encodes as its payload.
		streams, err := protocol.EffectiveStreams(channelOpts, cd, cid)
		if err != nil {
			p.reportNotEmitted(seqNr, cid, cd.ReportFormat, "effective_streams_underivable", "err", err)
			continue
		}
		values := out.reportValues(streams)

		report := protocol.Report{
			ConfigDigest:                    p.ConfigDigest,
			SeqNr:                           seqNr,
			ChannelID:                       cid,
			ValidAfterNanoseconds:           out.ValidAfterNanoseconds[cid],
			ObservationTimestampNanoseconds: out.ObservationTimestampNanoseconds,
			Values:                          values,
			Specimen:                        out.LifeCycleStage != protocol.LifeCycleStageProduction,
		}

		codec, exists := p.ReportCodecs[cd.ReportFormat]
		if !exists {
			p.reportNotEmitted(seqNr, cid, cd.ReportFormat, "codec_missing")
			continue
		}
		encoded, encErr := codec.Encode(report, cd, channelOpts)
		if encErr != nil {
			p.reportNotEmitted(seqNr, cid, cd.ReportFormat, "encode_failed", "err", encErr)
			continue
		}
		family, leaf, err := protocol.SigningFamily(cd)
		if err != nil {
			p.reportNotEmitted(seqNr, cid, cd.ReportFormat, "signing_scheme_unsupported", "err", err)
			continue
		}
		// Telemetry is captured only for a report that is emitted, which for a
		// leaf is once it is in a bundle.
		emitted := func() { p.captureReportTelemetry(report, cd, streams, out.LifeCycleStage) }
		// A leaf of a family too few oracles advertise is signed as a report
		// of its own, as on a build without signing schemes, so every oracle
		// returns the same report list.
		if leaf && slices.Contains(out.SigningFamilies, family) {
			bundler.add(family, cid, cid, cd.ReportFormat, encoded, emitted)
			continue
		}
		emitted()
		rwis = append(rwis, ocr3types.ReportPlus[llotypes.ReportInfo]{
			ReportWithInfo: ocr3types.ReportWithInfo[llotypes.ReportInfo]{
				Report: encoded,
				Info: llotypes.ReportInfo{
					LifeCycleStage: out.LifeCycleStage,
					ReportFormat:   cd.ReportFormat,
				},
			},
		})
	}

	rwis = append(rwis, bundler.bundles(p, seqNr, out.LifeCycleStage)...)

	// The staging marker goes last, so the other reports keep their positions,
	// and only within the report count limit.
	if out.LifeCycleStage == protocol.LifeCycleStageStaging && len(rwis) < protocol.MaxReportCount {
		marker, err := p.stagingMarker(seqNr)
		if err != nil {
			return nil, err
		}
		rwis = append(rwis, marker)
	}

	return rwis, nil
}

// stagingMarker is the marker report of a staging round (see
// protocol.EncodeStagingMarker). It is emitted in every staging round,
// independent of node local config, so every oracle returns the same report
// list.
func (p *Plugin) stagingMarker(seqNr uint64) (ocr3types.ReportPlus[llotypes.ReportInfo], error) {
	encoded, err := protocol.EncodeStagingMarker(p.ConfigDigest, seqNr)
	if err != nil {
		return ocr3types.ReportPlus[llotypes.ReportInfo]{}, fmt.Errorf("error encoding staging marker: %w", err)
	}
	return ocr3types.ReportPlus[llotypes.ReportInfo]{
		ReportWithInfo: ocr3types.ReportWithInfo[llotypes.ReportInfo]{
			Report: encoded,
			Info: llotypes.ReportInfo{
				LifeCycleStage: protocol.LifeCycleStageStaging,
				ReportFormat:   llotypes.ReportFormatJSON,
			},
		},
	}, nil
}

// maxUnreportableSamples bounds the channel IDs carried per reason, so one
// summary line stays readable on a DON with hundreds of channels.
const maxUnreportableSamples = 10

// unreportableTally aggregates the reasons a round found channels unreportable.
// A nil tally records nothing. flushKV passes one: it runs the same predicate
// over the same precursor to persist reportedLastRound, so letting it log too
// would only report every reason twice per round.
type unreportableTally struct {
	reasons map[string]*unreportableReason
}

// unreportableReason is one reason's aggregate: its metric label, how many
// channels hit it, a bounded sample of which, and the structured fields of the
// first occurrence as a worked example.
type unreportableReason struct {
	label    string
	count    int
	channels []llotypes.ChannelID
	detail   []any
}

// note records channelID as unreportable for reason. label is the reason's
// metric label: snake_case and from a fixed set, so it is safe as a label value.
func (t *unreportableTally) note(label, reason string, channelID llotypes.ChannelID, detail ...any) {
	if t == nil {
		return
	}
	if t.reasons == nil {
		t.reasons = map[string]*unreportableReason{}
	}
	r := t.reasons[reason]
	if r == nil {
		r = &unreportableReason{label: label, detail: detail}
		t.reasons[reason] = r
	}
	r.count++
	if len(r.channels) < maxUnreportableSamples {
		r.channels = append(r.channels, channelID)
	}
}

// log emits one warning per distinct reason, in a stable order.
func (t *unreportableTally) log(lggr logger.Logger, stage string, seqNr uint64) {
	if t == nil || len(t.reasons) == 0 {
		return
	}
	reasons := make([]string, 0, len(t.reasons))
	for reason := range t.reasons {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	for _, reason := range reasons {
		r := t.reasons[reason]
		kv := []any{"stage", stage, "seqNr", seqNr, "channels", r.count, "sampleChannelIDs", r.channels}
		kv = append(kv, r.detail...)
		lggr.Warnw("IsReportable=false; "+reason, kv...)
	}
}

// formatIsEncodable reports whether enough oracles advertised a report codec
// for format that a report encoded with it would actually be certified.
//
// support is the number of oracles whose last advertisement named each report
// format, counted over the cumulative c/codecs record rather than over this
// round's observations alone (see writeCodecSupport). It is read from replicated
// state, not from p.ReportCodecs, so this stays a pure function of it. An
// oracle that cannot encode still computes reportable=true when enough peers
// can.
func formatIsEncodable(support map[llotypes.ReportFormat]int, format llotypes.ReportFormat, f int, channelID llotypes.ChannelID, tally *unreportableTally) bool {
	if supporters := support[format]; supporters < 2*f+1 {
		tally.note("codec_support_insufficient", "too few oracles advertise a report codec for this format", channelID,
			"reportFormat", format, "supporters", supporters, "required", 2*f+1)
		return false
	}
	return true
}

// reportValues returns the aggregates a report carries for streams, in order.
// Reportability and emission both read values through it.
func (o precursor) reportValues(streams []llotypes.Stream) []protocol.StreamValue {
	values := make([]protocol.StreamValue, 0, len(streams))
	for _, strm := range streams {
		values = append(values, o.StreamAggregates[strm.StreamID][strm.Aggregator])
	}
	return values
}

// reportableChannels returns the sorted set of channels reportable in this
// (current) round (see isReportable). StateTransition calls it once and carries
// the result in the precursor.
func (o precursor) reportableChannels(minReportInterval uint64, f int, support map[llotypes.ReportFormat]int, optsCache *protocol.OptsCache, tally *unreportableTally) []llotypes.ChannelID {
	reportable := make([]llotypes.ChannelID, 0, len(o.ChannelDefinitions))
	for channelID := range o.ChannelDefinitions {
		if o.isReportable(channelID, minReportInterval, f, support, optsCache, tally) {
			reportable = append(reportable, channelID)
		}
	}
	sort.Slice(reportable, func(i, j int) bool { return reportable[i] < reportable[j] })
	return reportable
}

func (o precursor) isReportable(channelID llotypes.ChannelID, minReportInterval uint64, f int, support map[llotypes.ReportFormat]int, optsCache *protocol.OptsCache, tally *unreportableTally) bool {
	if o.LifeCycleStage == protocol.LifeCycleStageRetired {
		return false
	}
	cd, exists := o.ChannelDefinitions[channelID]
	if !exists || cd.Tombstone {
		return false
	}
	if cd.ReportFormat == llotypes.ReportFormatHistoryBackfill {
		if o.LifeCycleStage != protocol.LifeCycleStageProduction {
			// A staging instance does not backfill. It shares the job's
			// ChannelDefinitionCache with the production instance, so the
			// backfill channel is present here too, but as a new channel with a
			// watermark of 0 — it would replay the whole backfill from the
			// beginning for the length of the overlap window.
			//
			// That replay is not just wasted: promotion seeds
			// ValidAfterNanoseconds wholesale from the predecessor's retirement
			// report, so the staging watermark is discarded unread and the
			// backfill resumes at the predecessor's position regardless.
			// Skipping simply stops emitting reports that can never count.
			//
			// The stage is agreed, replicated state, so every oracle takes this
			// branch in the same round. StateTransition applies the same
			// condition to the watermark, so the two stay consistent.
			return false
		}
		_, _, opts, skipped, ok := selectBackfillCandidate(o.ChannelDefinitions, o.ValidAfterNanoseconds, o.ObservationTimestampNanoseconds, channelID, optsCache)
		if !ok {
			if skipped > 0 {
				tally.note("backfill_row_unemittable", "no emittable backfill row", channelID, "skipped", skipped)
			}
			return false
		}
		// Backfill reports are encoded with the target channel's codec, so the
		// target's format is the one that must be encodable DON-wide. Selection
		// above already established the target exists.
		return formatIsEncodable(support, o.ChannelDefinitions[opts.TargetChannelID].ReportFormat, f, channelID, tally)
	}
	validAfter, ok := o.ValidAfterNanoseconds[channelID]
	if !ok {
		return false
	}
	if o.ObservationTimestampNanoseconds < protocol.SaturatingAdd(validAfter, minReportInterval) || o.ObservationTimestampNanoseconds <= validAfter {
		return false
	}
	// The codec reads the same opts, so a channel whose opts do not decode
	// cannot be encoded. A format without a resolution mapping is refused the
	// same way rather than guessed. Treat both as unreportable so validAfter
	// does not advance over a round that emitted nothing.
	res, err := protocol.ReportTimeResolution(optsCache, cd, channelID)
	if err != nil {
		tally.note("time_resolution_unavailable", "channel time resolution unavailable", channelID, "err", err)
		return false
	}
	// Require validAfter and the observation timestamp to fall in distinct ticks
	// of the report format resolution, so the encoded validity window is not
	// inverted.
	if tickOverlap(validAfter, o.ObservationTimestampNanoseconds, res) {
		return false
	}
	if !formatIsEncodable(support, cd.ReportFormat, f, channelID, tally) {
		return false
	}
	// The time gates and codec support above depend only on agreed state. Run
	// them before the value checks so a channel that cannot report this round
	// is not tallied for values it would not carry, and a missing codec is not
	// masked by a transient missing value.
	//
	// Reportability and emission must agree on what the report carries. Reports
	// derives the report's values from protocol.EffectiveStreams, so the same
	// derivation has to succeed here: if it fails there, the report is skipped
	// while the channel is still counted as reported and validAfter advances
	// over a round that emitted nothing — a silent coverage gap.
	//
	// EffectiveStreams is a pure function of (definition, opts), so it is safe
	// in the state transition. Codec lookup and Encode are not: p.ReportCodecs
	// is node-local, and reading it here would make the state transition
	// node-dependent. The value range rules the codecs apply are checked here
	// through protocol.CheckEncodableValues, which the codecs share. Other
	// Encode failures remain outside this predicate.
	//
	// When one of them fails, Reports skips the channel and the watermark still
	// advances over the round. This is deliberate. Those failures come from
	// configuration and fail again in every round, so holding the watermark
	// would recover nothing and only widen the next report's interval. Reports
	// logs each skip at error level and counts it in reportsNotEmittedMetric.
	streams, err := protocol.EffectiveStreams(optsCache, cd, channelID)
	if err != nil {
		tally.note("effective_streams_underivable", "cannot derive effective streams", channelID, "err", err)
		return false
	}
	// Every value the report carries must be present. Codecs do not encode a
	// missing value, and a missing calculated stream means its expression failed
	// (bad input, eval error, or history still warming up). Holding the
	// watermark over such a round lets the next report cover it once the values
	// are back.
	//
	// This applies regardless of DisableNilStreamValues, which v31 ignores and
	// treats as always set.
	values := o.reportValues(streams)
	for i, v := range values {
		if v == nil {
			tally.note("nil_stream_value", "nil stream value", channelID, "streamID", streams[i].StreamID, "aggregator", streams[i].Aggregator)
			return false
		}
	}
	// A value outside the integer range its format encodes it in fails Encode.
	// It depends on the data, so it can come back into range. Holding the
	// watermark over such a round lets the next report cover it.
	if err := protocol.CheckEncodableValues(optsCache, cd, channelID, values); err != nil {
		tally.note("stream_value_unencodable", "stream value not encodable", channelID, "err", err)
		return false
	}
	return true
}
