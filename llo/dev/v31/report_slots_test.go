package llo

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// slotPrecursor has channels 1..n, all reportable, each channel's watermark
// its ID.
func slotPrecursor(n int) *precursor {
	o := &precursor{
		LifeCycleStage:        protocol.LifeCycleStageProduction,
		ChannelDefinitions:    llotypes.ChannelDefinitions{},
		ValidAfterNanoseconds: map[llotypes.ChannelID]uint64{},
	}
	for i := range n {
		id := llotypes.ChannelID(i + 1)
		o.ChannelDefinitions[id] = llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked}
		o.ValidAfterNanoseconds[id] = uint64(id)
		o.ReportableChannelIDs = append(o.ReportableChannelIDs, id)
	}
	return o
}

func Test_FitReportSlots(t *testing.T) {
	t.Run("keeps every channel that fits", func(t *testing.T) {
		o := slotPrecursor(protocol.MaxReportCount)
		o.fitReportSlots(&unreportableTally{})
		assert.Len(t, o.ReportableChannelIDs, protocol.MaxReportCount)
	})

	t.Run("keeps the oldest watermarks", func(t *testing.T) {
		o := slotPrecursor(3000)
		for id := range o.ValidAfterNanoseconds {
			o.ValidAfterNanoseconds[id] = uint64(3001 - id)
		}
		tally := &unreportableTally{}
		o.fitReportSlots(tally)
		require.Len(t, o.ReportableChannelIDs, protocol.MaxReportCount)
		assert.Equal(t, llotypes.ChannelID(1001), o.ReportableChannelIDs[0])
		assert.Equal(t, llotypes.ChannelID(3000), o.ReportableChannelIDs[protocol.MaxReportCount-1])
		assert.Equal(t, 1000, tally.reasons["the round's reports would exceed libocr's report count"].count)
	})

	t.Run("staging keeps a slot for its marker", func(t *testing.T) {
		o := slotPrecursor(protocol.MaxReportCount)
		o.LifeCycleStage = protocol.LifeCycleStageStaging
		o.fitReportSlots(&unreportableTally{})
		assert.Len(t, o.ReportableChannelIDs, protocol.MaxReportCount-1)
		assert.NotContains(t, o.ReportableChannelIDs, llotypes.ChannelID(protocol.MaxReportCount))
	})

	t.Run("backfill reports after every live channel", func(t *testing.T) {
		o := slotPrecursor(protocol.MaxReportCount + 1)
		o.ChannelDefinitions[1] = llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatHistoryBackfill}
		o.fitReportSlots(&unreportableTally{})
		assert.NotContains(t, o.ReportableChannelIDs, llotypes.ChannelID(1))
		assert.Len(t, o.ReportableChannelIDs, protocol.MaxReportCount)
	})

	t.Run("no channel waits more than a few rounds", func(t *testing.T) {
		// 5,000 channels, all reportable every round: a channel that reports
		// moves its watermark to the round, so the ones left out are the
		// oldest next round.
		o := slotPrecursor(5000)
		all := slices.Clone(o.ReportableChannelIDs)
		last := map[llotypes.ChannelID]int{}
		maxGap := 0
		for round := 1; round <= 20; round++ {
			o.ReportableChannelIDs = slices.Clone(all)
			o.fitReportSlots(&unreportableTally{})
			require.Len(t, o.ReportableChannelIDs, protocol.MaxReportCount)
			for _, id := range o.ReportableChannelIDs {
				if prev, ok := last[id]; ok {
					maxGap = max(maxGap, round-prev)
				}
				last[id] = round
				o.ValidAfterNanoseconds[id] = 1<<40 + uint64(round)
			}
		}
		assert.Len(t, last, 5000)
		assert.Equal(t, 3, maxGap)
	})
}
