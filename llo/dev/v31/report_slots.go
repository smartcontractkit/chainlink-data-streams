package llo

import (
	"cmp"
	"slices"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// fitReportSlots keeps the reports Reports will emit for this precursor
// within protocol.MaxReportCount. Each reportable channel emits one report,
// and a staging round keeps one slot for its marker.
//
// When the reportable channels need more slots than that, the channels whose
// watermark is oldest report first, and backfill channels only after every
// live channel. The others stay unreportable this round. Their watermark
// doesn't move, so their next report covers the rounds they missed. A
// deferred live channel's watermark only ages, so it can't be passed over for
// long. A backfill waits while live channels fill the round, which can't last
// while the channel cap is MaxReportCount: only the staging marker's slot is
// ever short.
func (o *precursor) fitReportSlots(tally *unreportableTally) {
	budget := protocol.MaxReportCount
	if o.LifeCycleStage == protocol.LifeCycleStageStaging {
		budget--
	}
	if len(o.ReportableChannelIDs) <= budget {
		return
	}

	type slotUse struct {
		id       llotypes.ChannelID
		backfill bool
	}
	uses := make([]slotUse, len(o.ReportableChannelIDs))
	for i, id := range o.ReportableChannelIDs {
		uses[i] = slotUse{id: id, backfill: o.ChannelDefinitions[id].ReportFormat == llotypes.ReportFormatHistoryBackfill}
	}
	slices.SortFunc(uses, func(a, b slotUse) int {
		if a.backfill != b.backfill {
			if a.backfill {
				return 1
			}
			return -1
		}
		if c := cmp.Compare(o.ValidAfterNanoseconds[a.id], o.ValidAfterNanoseconds[b.id]); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	for _, u := range uses[budget:] {
		tally.note("report_slots_exhausted", "the round's reports would exceed libocr's report count", u.id,
			"maxReportCount", protocol.MaxReportCount)
	}
	kept := o.ReportableChannelIDs[:0]
	for _, u := range uses[:budget] {
		kept = append(kept, u.id)
	}
	slices.Sort(kept)
	o.ReportableChannelIDs = kept
}
