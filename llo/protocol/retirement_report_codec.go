package protocol

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/goccy/go-json"

	"google.golang.org/protobuf/proto"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

type RetirementReportCodec interface {
	Encode(RetirementReport) ([]byte, error)
	Decode([]byte) (RetirementReport, error)
}

var (
	_ RetirementReportCodec = StandardRetirementReportCodec{}
	_ RetirementReportCodec = CompactRetirementReportCodec{}
)

// StandardRetirementReportCodec writes retirement reports as JSON. It reads
// both forms (see DecodeRetirementReport).
type StandardRetirementReportCodec struct{}

func (r StandardRetirementReportCodec) Encode(report RetirementReport) ([]byte, error) {
	return json.Marshal(report)
}

func (r StandardRetirementReportCodec) Decode(data []byte) (RetirementReport, error) {
	return DecodeRetirementReport(data)
}

// CompactRetirementReportCodec writes retirement reports as a format byte
// followed by an LLORetirementReportProto, about a fifth the size of the JSON
// form, and reads both forms (see DecodeRetirementReport). Watermarks are
// close to each other, so a channel takes about 6 bytes, where JSON spends
// about 27.
//
// It always says which channels were history backfills: a report with a nil
// HistoryBackfill is written as one with none.
type CompactRetirementReportCodec struct{}

// compactRetirementReportVersion starts a compact retirement report. No JSON
// document starts with it.
const compactRetirementReportVersion byte = 1

func (CompactRetirementReportCodec) Encode(report RetirementReport) ([]byte, error) {
	ids := make([]llotypes.ChannelID, 0, len(report.ValidAfterNanoseconds))
	for id := range report.ValidAfterNanoseconds {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	pb := &LLORetirementReportProto{
		ProtocolVersion:  report.ProtocolVersion,
		ChannelIDGaps:    make([]uint32, len(ids)),
		ValidAfterDeltas: make([]int64, len(ids)),
	}
	prevID, prev := llotypes.ChannelID(0), uint64(0)
	prevPos := 0
	for i, id := range ids {
		pb.ChannelIDGaps[i] = id - prevID
		va := report.ValidAfterNanoseconds[id]
		// The reader adds the difference back modulo 2^64, which restores any
		// watermark exactly.
		pb.ValidAfterDeltas[i] = int64(va - prev) //nolint:gosec // G115 wraps on purpose
		prevID, prev = id, va
		if target, ok := report.HistoryBackfill[id]; ok {
			pb.HistoryBackfillIndexGaps = append(pb.HistoryBackfillIndexGaps, uint32(i-prevPos)) //nolint:gosec // G115 bounded by the channel count
			pb.HistoryBackfillTargets = append(pb.HistoryBackfillTargets, target)
			prevPos = i
		}
	}
	if len(pb.HistoryBackfillIndexGaps) != len(report.HistoryBackfill) {
		return nil, errors.New("retirement report names history backfill channels without a watermark")
	}
	return proto.MarshalOptions{Deterministic: true}.MarshalAppend([]byte{compactRetirementReportVersion}, pb)
}

func (CompactRetirementReportCodec) Decode(data []byte) (RetirementReport, error) {
	return DecodeRetirementReport(data)
}

// DecodeRetirementReport decodes a retirement report in either form. Blue/green
// handovers run both protocol versions in one binary, so a successor of either
// version reads a predecessor of either.
func DecodeRetirementReport(data []byte) (RetirementReport, error) {
	if len(data) > 0 && data[0] == compactRetirementReportVersion {
		return decodeCompactRetirementReport(data[1:])
	}
	var report RetirementReport
	if err := json.Unmarshal(data, &report); err != nil {
		return RetirementReport{}, err
	}
	if n := len(report.ValidAfterNanoseconds); n > MaxRetirementReportChannels {
		return RetirementReport{}, fmt.Errorf("retirement report has %d channels, max %d", n, MaxRetirementReportChannels)
	}
	return report, nil
}

func decodeCompactRetirementReport(b []byte) (RetirementReport, error) {
	var pb LLORetirementReportProto
	if err := proto.Unmarshal(b, &pb); err != nil {
		return RetirementReport{}, fmt.Errorf("compact retirement report: %w", err)
	}
	count := len(pb.ChannelIDGaps)
	if count > MaxRetirementReportChannels {
		return RetirementReport{}, fmt.Errorf("retirement report has %d channels, max %d", count, MaxRetirementReportChannels)
	}
	if len(pb.ValidAfterDeltas) != count {
		return RetirementReport{}, fmt.Errorf("retirement report has %d channel IDs and %d watermarks", count, len(pb.ValidAfterDeltas))
	}
	report := RetirementReport{
		ProtocolVersion:       pb.ProtocolVersion,
		ValidAfterNanoseconds: make(map[llotypes.ChannelID]uint64, count),
		HistoryBackfill:       make(map[llotypes.ChannelID]llotypes.ChannelID, len(pb.HistoryBackfillIndexGaps)),
	}
	ids := make([]llotypes.ChannelID, count)
	id, prev := uint64(0), uint64(0)
	for i, gap := range pb.ChannelIDGaps {
		if i > 0 && gap == 0 {
			return RetirementReport{}, errors.New("retirement report channel IDs not strictly ascending")
		}
		id += uint64(gap)
		if id > math.MaxUint32 {
			return RetirementReport{}, errors.New("retirement report channel ID out of range")
		}
		ids[i] = llotypes.ChannelID(id)
		prev += uint64(pb.ValidAfterDeltas[i]) //nolint:gosec // G115 wraps on purpose
		report.ValidAfterNanoseconds[ids[i]] = prev
	}
	if len(pb.HistoryBackfillTargets) != len(pb.HistoryBackfillIndexGaps) {
		return RetirementReport{}, fmt.Errorf("retirement report has %d history backfills and %d targets", len(pb.HistoryBackfillIndexGaps), len(pb.HistoryBackfillTargets))
	}
	pos := uint64(0)
	for i, gap := range pb.HistoryBackfillIndexGaps {
		if i > 0 && gap == 0 {
			return RetirementReport{}, errors.New("retirement report history backfill positions not strictly ascending")
		}
		pos += uint64(gap)
		if pos >= uint64(count) {
			return RetirementReport{}, errors.New("retirement report history backfill position out of range")
		}
		report.HistoryBackfill[ids[pos]] = pb.HistoryBackfillTargets[i]
	}
	return report, nil
}
