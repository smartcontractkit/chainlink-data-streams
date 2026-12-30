package llo

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/smartcontractkit/libocr/offchainreporting2/types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	"golang.org/x/exp/maps"

	"github.com/smartcontractkit/chainlink-data-streams/llo/datasource"
	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

func (p *Plugin) observation(ctx context.Context, outctx ocr3types.OutcomeContext, query types.Query) (types.Observation, error) {
	// NOTE: First sequence number is always 1 (0 is invalid)
	if outctx.SeqNr < 1 {
		return types.Observation{}, fmt.Errorf("got invalid seqnr=%d, must be >=1", outctx.SeqNr)
	} else if outctx.SeqNr == 1 {
		// First round always has empty PreviousOutcome
		// Don't bother observing on the first ever round, because the result
		// will never be used anyway.
		// See case at the top of Outcome()
		return types.Observation{}, nil
	}
	// SeqNr==2 will have no channel definitions yet, so will not make any
	// observations, but it may vote to add new channel definitions

	previousOutcome, err := p.OutcomeCodec.Decode(outctx.PreviousOutcome)
	if err != nil {
		return nil, fmt.Errorf("error unmarshalling previous outcome: %w", err)
	}

	var obs Observation

	if previousOutcome.LifeCycleStage == protocol.LifeCycleStageRetired {
		p.Logger.Debugw("Node is retired, will generate empty observation", "stage", "Observation", "seqNr", outctx.SeqNr)
	} else {
		// Drop the facts of channels that are no longer committed. A channel
		// still being added is recorded again by the admission check below.
		p.ChannelAnalysisCache.Prune(previousOutcome.ChannelDefinitions)
		if badChannels, verifyErr := protocol.UnverifiableChannelIDsWithCache(p.ReportCodecs, previousOutcome.ChannelDefinitions, p.ChannelAnalysisCache); len(badChannels) > 0 || verifyErr != nil {
			p.Logger.Errorw("Agreed channel definitions fail baseline verification on this build", "stage", "Observation", "seqNr", outctx.SeqNr, "channelIDs", sortedChannelIDSet(badChannels), "err", verifyErr)
		}

		// Only try to fetch this from the cache if this instance if configured
		// with a predecessor and we're still in the staging stage.
		if p.PredecessorConfigDigest != nil && previousOutcome.LifeCycleStage == protocol.LifeCycleStageStaging {
			var err2 error
			obs.AttestedPredecessorRetirement, err2 = p.PredecessorRetirementReportCache.AttestedRetirementReport(*p.PredecessorConfigDigest)
			if err2 != nil {
				// Best-effort: Outcome only needs one node to supply a valid
				// retirement report, so omit it rather than failing the round.
				obs.AttestedPredecessorRetirement = nil
				p.Logger.Errorw("Failed to fetch attested retirement report from cache, omitting it from this observation", "stage", "Observation", "seqNr", outctx.SeqNr, "err", err2)
			}
		}

		obs.ShouldRetire, err = p.ShouldRetireCache.ShouldRetire(p.ConfigDigest)
		if err != nil {
			// Best-effort: retirement is decided by a quorum of votes, so
			// abstain rather than failing the round.
			obs.ShouldRetire = false
			p.Logger.Errorw("Failed to fetch shouldRetire from cache, not voting to retire this round", "stage", "Observation", "seqNr", outctx.SeqNr, "err", err)
		}
		if obs.ShouldRetire && p.Config.VerboseLogging {
			p.Logger.Debugw("Voting to retire", "seqNr", outctx.SeqNr, "stage", "Observation")
		}

		// vote to remove channel ids if they're in the previous outcome
		// ChannelDefinitions
		obs.RemoveChannelIDs = map[llotypes.ChannelID]struct{}{}
		// vote to add channel definitions that aren't present in the previous
		// outcome ChannelDefinitions
		{
			// NOTE: Be careful using maps, since key ordering is randomized! All
			// addition/removal lists must be built deterministically so that nodes
			// can agree on the same set of changes.
			//
			// ChannelIDs should always be sorted the same way (channel ID ascending).
			expectedChannelDefs, unsupported := withoutSigningSchemes(previousOutcome.ChannelDefinitions, p.ChannelDefinitionCache.Definitions(previousOutcome.ChannelDefinitions))
			if len(unsupported) > 0 {
				p.Logger.Errorw("ChannelDefinitionCache.Definitions has channels with a signing scheme, which LLO v30 does not support, or changes that depend on one, not voting for them", "channelIDs", unsupported)
			}
			// Only the channels this node would vote to add or change are held
			// to the admission-only checks; the ones already committed are not,
			// or a grandfathered channel would freeze channel voting entirely.
			admitting := protocol.ChangedChannelIDs(previousOutcome.ChannelDefinitions, expectedChannelDefs)
			if err = protocol.VerifyChannelDefinitionsForAdmissionWithCache(p.ReportCodecs, expectedChannelDefs, admitting, previousOutcome.ObservationTimestampNanoseconds, p.ChannelAnalysisCache); err != nil {
				// If channel definitions is invalid, do not error out but instead
				// don't vote on any new channels.
				//
				// This prevents protocol halts in the event of an invalid channel
				// definitions file.
				p.Logger.Errorw("ChannelDefinitionCache.Definitions is invalid", "err", err)
			} else {
				removeChannelDefinitions := protocol.SubtractChannelDefinitions(previousOutcome.ChannelDefinitions, expectedChannelDefs, protocol.MaxObservationRemoveChannelIDsLength)
				for channelID := range removeChannelDefinitions {
					obs.RemoveChannelIDs[channelID] = struct{}{}
				}

				// NOTE: This is slow because it deeply compares every value in the map.
				// To improve performance, consider changing channel voting to happen
				// every N rounds instead of every round. Or, alternatively perhaps the
				// first e.g. 100 rounds could check every round to allow for fast feed
				// spinup, then after that every 10 or 100 rounds.
				obs.UpdateChannelDefinitions = make(llotypes.ChannelDefinitions)
				expectedChannelIDs := maps.Keys(expectedChannelDefs)
				// Sort so we cut off deterministically
				sortChannelIDs(expectedChannelIDs)
				for _, channelID := range expectedChannelIDs {
					prev, exists := previousOutcome.ChannelDefinitions[channelID]
					channelDefinition := expectedChannelDefs[channelID]
					if exists && prev.Equals(channelDefinition) {
						continue
					}
					// Add or replace channel
					obs.UpdateChannelDefinitions[channelID] = channelDefinition
					if len(obs.UpdateChannelDefinitions) >= protocol.MaxObservationUpdateChannelDefinitionsLength {
						// Never add more than MaxObservationUpdateChannelDefinitionsLength
						break
					}
				}
			}

			if len(obs.UpdateChannelDefinitions) > 0 {
				p.Logger.Debugw("Voting to update channel definitions",
					"updateChannelDefinitions", obs.UpdateChannelDefinitions,
					"seqNr", outctx.SeqNr,
					"stage", "Observation")
			}
			if len(obs.RemoveChannelIDs) > 0 {
				p.Logger.Debugw("Voting to remove channel definitions",
					"removeChannelIDs", obs.RemoveChannelIDs,
					"seqNr", outctx.SeqNr,
					"stage", "Observation",
				)
			}
		}

		if len(previousOutcome.ChannelDefinitions) == 0 {
			p.Logger.Debugw("ChannelDefinitions is empty, will not generate any observations", "stage", "Observation", "seqNr", outctx.SeqNr)
		} else {
			obs.StreamValues = make(protocol.StreamValues)
			for _, channelDefinition := range previousOutcome.ChannelDefinitions {
				if channelDefinition.Tombstone {
					continue
				}

				for _, strm := range channelDefinition.Streams {
					// Calculated streams have no values to observe
					if strm.Aggregator == llotypes.AggregatorCalculated {
						continue
					}
					obs.StreamValues[strm.StreamID] = nil
				}
			}

			// NOTE: Timeouts/context cancelations are likely to be rather
			// common here, since Observe may have to query 100s of streams,
			// any one of which could be slow.
			observationCtx, cancel := context.WithTimeout(ctx, p.MaxDurationObservation)
			defer cancel()

			opts := datasource.NewDSOpts(p.Config.VerboseLogging, outctx.SeqNr, p.ConfigDigest, time.Now(), previousOutcome.LifeCycleStage)
			if err = p.DataSource.Observe(observationCtx, obs.StreamValues, opts); err != nil {
				return nil, fmt.Errorf("DataSource.Observe error: %w", err)
			}
		}
	}

	obsTSNanos := time.Now().UnixNano()
	if obsTSNanos < 0 {
		// Invariant violation; we should never see a negative time
		return nil, fmt.Errorf("negative observation timestamps are not supported, got: %d", obsTSNanos)
	}
	obs.UnixTimestampNanoseconds = uint64(obsTSNanos)

	serialized, err := p.ObservationCodec.Encode(obs)
	if err != nil {
		return nil, fmt.Errorf("Observation encode error: %w", err)
	}

	return serialized, nil
}

// sortedChannelIDSet renders a channel ID set in ascending order, for logs.
func sortedChannelIDSet(set map[llotypes.ChannelID]struct{}) []llotypes.ChannelID {
	ids := make([]llotypes.ChannelID, 0, len(set))
	for channelID := range set {
		ids = append(ids, channelID)
	}
	sortChannelIDs(ids)
	return ids
}

type Observation struct {
	// Attested (i.e. signed by f+1 oracles) retirement report from predecessor
	// protocol instance
	AttestedPredecessorRetirement []byte
	// Should this protocol instance be retired?
	ShouldRetire bool
	// Timestamp from when observation is made
	// Note that this is the timestamp immediately before we initiate any
	// observations
	UnixTimestampNanoseconds uint64
	// Votes to remove/add channels. Subject to MAX_OBSERVATION_*_LENGTH limits
	RemoveChannelIDs map[llotypes.ChannelID]struct{}
	// Votes to add or replace channel definitions
	UpdateChannelDefinitions llotypes.ChannelDefinitions
	// Observed (numeric) stream values. Subject to
	// MaxObservationStreamValuesLength limit
	StreamValues protocol.StreamValues
}

// deterministic sort of channel IDs
func sortChannelIDs(cids []llotypes.ChannelID) {
	sort.Slice(cids, func(i, j int) bool {
		return cids[i] < cids[j]
	})
}

// withoutSigningSchemes returns expected with every channel that sets a
// SigningScheme reverted to its committed definition, or left out if it has
// none, and the reverted channel IDs in ascending order. v30 signs every report
// on its own, so it never votes for such a channel, which a channel
// definitions cache shared with a v31 instance can hold. A channel committed
// with its scheme, and unchanged, is left as it is: v30 neither votes for it
// nor removes it. Taking it out of the set instead would leave a committed
// backfill without its target, which fails verification for the whole set and
// stops every vote, unrelated ones included. A history_backfill channel that
// no longer matches its target is reverted too, or admission would fail for the
// whole set. Reverting it restores the target it is committed with, so when
// that target changes in a way the committed backfill doesn't match, the
// target's change is held as well. A tombstone is kept with its scheme
// dropped, so v30 can retire a channel v31 signs in a bundle; it isn't checked
// against a target.
func withoutSigningSchemes(committed, expected llotypes.ChannelDefinitions) (llotypes.ChannelDefinitions, []llotypes.ChannelID) {
	var out llotypes.ChannelDefinitions
	var unsupported []llotypes.ChannelID
	clone := func() {
		if out == nil {
			// expected may share its backing map with the previous outcome.
			out = maps.Clone(expected)
		}
	}
	revert := func(channelID llotypes.ChannelID) {
		clone()
		// A committed channel keeps its committed definition, with or without
		// a scheme. Dropping it would also make v30 vote to remove a channel it
		// does not understand.
		if prev, ok := committed[channelID]; ok {
			out[channelID] = prev
		} else {
			delete(out, channelID)
		}
		unsupported = append(unsupported, channelID)
	}
	for channelID, cd := range expected {
		switch {
		case cd.SigningScheme == llotypes.SigningSchemeDefault:
		case cd.Tombstone:
			// A tombstone is never signed, so v30 drops its scheme and
			// commits it. v30 does not encode the scheme in observations,
			// so keeping it would make the expected definition differ from
			// the committed one every round.
			clone()
			cd.SigningScheme = llotypes.SigningSchemeDefault
			out[channelID] = cd
		default:
			if prev, ok := committed[channelID]; ok && prev.Equals(cd) {
				// Committed as it is: nothing to vote for, and nothing to leave out.
				continue
			}
			revert(channelID)
		}
	}
	if out == nil {
		return expected, nil
	}
	// Each step reverts a channel that differs from its committed definition,
	// so this ends. Channel IDs go in order so every oracle holds the same
	// changes back.
	ids := maps.Keys(expected)
	sortChannelIDs(ids)
	asCommitted := func(channelID llotypes.ChannelID) bool {
		cd, inOut := out[channelID]
		prev, inCommitted := committed[channelID]
		return inOut == inCommitted && (!inOut || prev.Equals(cd))
	}
	for changed := true; changed; {
		changed = false
		for _, channelID := range ids {
			cd, ok := out[channelID]
			if !ok || cd.Tombstone || cd.ReportFormat != llotypes.ReportFormatHistoryBackfill {
				continue
			}
			if protocol.ValidateHistoryBackfillAgainstDefinitions(cd, out, 0) == nil &&
				protocol.ValidateHistoryBackfillTarget(cd, out) == nil {
				continue
			}
			if !asCommitted(channelID) {
				revert(channelID)
				changed = true
				continue
			}
			opts, err := protocol.ParseHistoryBackfillOpts(cd.Opts)
			if err == nil && !asCommitted(opts.TargetChannelID) {
				revert(opts.TargetChannelID)
				changed = true
			}
		}
	}
	sort.Slice(unsupported, func(i, j int) bool { return unsupported[i] < unsupported[j] })
	return out, unsupported
}
