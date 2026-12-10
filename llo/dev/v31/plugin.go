package llo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"golang.org/x/exp/maps"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol/calculated"

	"github.com/smartcontractkit/libocr/commontypes"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	"github.com/smartcontractkit/libocr/quorumhelper"
	"google.golang.org/protobuf/proto"
)

// Config holds v31 plugin behavior toggles.
type Config struct {
	// VerboseLogging enables additional, potentially expensive logging.
	VerboseLogging bool
	// CaptureStagingTelemetry makes a staging instance emit plugin telemetry
	// (outcome, report, attributed observation) as a production one does. Off,
	// only production rounds emit.
	CaptureStagingTelemetry bool
}

var _ ocr3_1types.ReportingPlugin[llotypes.ReportInfo] = &Plugin{}

// Plugin is the OCR3.1 LLO reporting plugin.
type Plugin struct {
	Config                           Config
	PredecessorConfigDigest          *ocrtypes.ConfigDigest
	ConfigDigest                     ocrtypes.ConfigDigest
	PredecessorRetirementReportCache protocol.PredecessorRetirementReportCache
	ShouldRetireCache                ShouldRetireCache
	ChannelDefinitionCache           llotypes.ChannelDefinitionCache
	DataSource                       DataSource
	Logger                           logger.Logger
	N                                int
	F                                int
	OracleID                         commontypes.OracleID
	RetirementReportCodec            protocol.RetirementReportCodec
	// ReportCodecs must not change after construction: ChannelAnalysisCache
	// keys the facts derived from them by definition alone.
	ReportCodecs map[llotypes.ReportFormat]protocol.ReportCodec
	// SigningFamilies are the signing families this oracle can sign a bundle
	// of, which needs the family key in its keyring. They are advertised with
	// the report codecs, and Reports bundles a family only once 2f+1 oracles
	// advertise it.
	SigningFamilies map[llotypes.ReportFormat]struct{}
	DonID           uint32
	// freshnessMetrics is set by the factory. Nil records nothing.
	freshnessMetrics *freshnessMetrics
	// precursorMetrics is set by the factory. Nil records nothing.
	precursorMetrics *precursorMetrics
	// ChannelCache memoizes the channel definitions record, together with the
	// opts decoded from it, across rounds so it is re-read only when its
	// sequence number changes. May be nil, in which case a fresh generation is
	// built every round. Never read opts from anywhere else: each round must use
	// the generation it loaded (kvState.opts), or a concurrently running round
	// could swap decoded opts out from under it.
	ChannelCache *protocol.ChannelCache

	// ChannelAnalysisCache memoizes the per-definition verification checks, whose
	// cost is dominated by decoding channel opts. Verification runs three times
	// per round over largely identical sets: the committed definitions and the
	// desired ones in Observation, and the set each update-carrying observation
	// advocates in ValidateObservation. One cache is shared by all of them, so
	// the parallel ValidateObservation calls hit what Observation already
	// decoded. Only Observation records entries: ValidateObservation reads
	// through a read-only view, so peers cannot evict them. May be nil, in
	// which case nothing is memoized.
	ChannelAnalysisCache *protocol.ChannelAnalysisCache

	// ExpressionPins keeps the expressions this instance evaluates in the
	// shared analysis cache, so expressions analyzed for admission and peer
	// validation cannot evict their compiled programs. May be nil, in which
	// case nothing is pinned.
	ExpressionPins *calculated.ExpressionPins

	// BlobPayloads memoizes blob payloads decoded within one round, so a handle
	// referenced by an observation is fetched and decompressed once for
	// ValidateObservation and StateTransition together. May be nil, in which
	// case nothing is memoized.
	BlobPayloads *blobPayloadCache

	// Optional telemetry sinks; best-effort, non-blocking.
	OutcomeTelemetryCh chan<- *protocol.LLOOutcomeTelemetry
	ReportTelemetryCh  chan<- *protocol.LLOReportTelemetry

	// attributedObservationTelemeter, if set, emits the decoded observation of
	// every oracle in rounds that emit telemetry and this oracle is an emitter for.
	attributedObservationTelemeter *attributedObservationTelemeter

	// pump gathers stream observations and broadcasts them as blobs off the OCR
	// critical path. Observation only picks up the handle it parked.
	pump *blobPump

	// From offchain config
	ProtocolVersion                     uint32
	DefaultMinReportIntervalNanoseconds uint64
	// AggregationFaultTolerance is how many Byzantine contributors per-stream
	// aggregation tolerates. It sets the contribution floor, see
	// minContributions.
	AggregationFaultTolerance int

	// MinRoundInterval is the configured DeltaRound, from the shared OCR config.
	// It floors the round interval the state transition measures from agreed
	// timestamps. See roundIntervalEstimate.
	MinRoundInterval time.Duration
}

// minContributions is the contribution floor: the fewest contributions a stream
// aggregate may be built from. 2*AggregationFaultTolerance+1 keeps the result
// inside the honest value range when up to AggregationFaultTolerance
// contributors are Byzantine.
//
// Distinct from the consensus quorum, which counts attributed observations, not
// the per-stream contributions inside them.
func (p *Plugin) minContributions() int { return 2*p.AggregationFaultTolerance + 1 }

// Query is empty: LLO oracles do not coordinate on what to observe.
func (p *Plugin) Query(ctx context.Context, seqNr uint64, _ ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobBroadcastFetcher) (ocrtypes.Query, error) {
	return nil, nil
}

// Observation reads current state from the KeyValueState, votes on channel
// changes, and returns a serialized observation referencing the blob of stream
// values most recently gathered by the blob pump.
// The per-round BlobBroadcastFetcher is unused: broadcasting happens in the blob
// pump, which holds the identical fetcher handed to the factory.
//
// MaxDurationObservation is not enforced by OCR3.1 (it only logs a warning), so
// ctx carries no observation deadline. Observation never waits on the blob
// pump: it takes whatever snapshot is parked.
func (p *Plugin) Observation(ctx context.Context, seqNr uint64, _ ocrtypes.AttributedQuery, kvReader ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobBroadcastFetcher) (ocrtypes.Observation, error) {
	if seqNr < 1 {
		return nil, fmt.Errorf("got invalid seqnr=%d, must be >=1", seqNr)
	} else if seqNr == 1 {
		// First round: state is empty and the result is never used (see StateTransition).
		return nil, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("observation canceled: %w", err)
	}

	// A retired instance's state transition ignores observations (see
	// retiredStateTransition), so it observes nothing and votes on nothing.
	stage, err := readLifecycle(kvReader)
	if err != nil {
		return nil, fmt.Errorf("failed to load KV state: %w", err)
	}
	if stage == protocol.LifeCycleStageRetired {
		p.Logger.Debugw("Node is retired, will generate empty observation", "stage", "Observation", "seqNr", seqNr)
		return nil, nil
	}

	state, err := loadColdKVState(kvReader, p.ChannelCache)
	if err != nil {
		return nil, fmt.Errorf("failed to load KV state: %w", err)
	}

	var obs Observation

	// Committed state is replicated, so failing verification here on every
	// node would halt the DON with no way out, as the nodes would never vote
	// to remove offending channels.
	// For a DON where all participants share the same version this is unreachable,
	// as ValidateObservation runs the same baseline checks over the merged set,
	// but a version skew can make it reachable.
	// Report the finding and carry on, which is the same treatment the
	// admission-only findings get in voteOnChannels.
	// The committed set is the authority on which channels exist, so this is
	// where entries for channels that are gone are dropped.
	p.ChannelAnalysisCache.Prune(state.channelDefinitions)
	if badChannels, verifyErr := protocol.UnverifiableChannelIDsWithCache(p.ReportCodecs, state.channelDefinitions, p.ChannelAnalysisCache); len(badChannels) > 0 || verifyErr != nil {
		p.Logger.Errorw("Committed channel definitions fail baseline verification on this build", "stage", "Observation", "seqNr", seqNr, "channelIDs", sortedChannelIDSet(badChannels), "err", verifyErr)
	}

	if p.PredecessorConfigDigest != nil && state.lifeCycleStage == protocol.LifeCycleStageStaging {
		obs.AttestedPredecessorRetirement, err = p.PredecessorRetirementReportCache.AttestedRetirementReport(*p.PredecessorConfigDigest)
		if err == nil {
			err = validateAttestedPredecessorRetirement(obs.AttestedPredecessorRetirement)
		}
		if err != nil {
			// Best-effort: the state transition only needs one node to
			// supply a valid retirement report, so omit it rather than
			// failing the round.
			obs.AttestedPredecessorRetirement = nil
			p.Logger.Errorw("Failed to fetch a usable attested retirement report from cache, omitting it from this observation", "stage", "Observation", "seqNr", seqNr, "err", err)
		}
		if len(obs.AttestedPredecessorRetirement) != 0 {
			p.voteOnPredecessorConfig(&obs, seqNr)
		}
	}

	obs.ShouldRetire, err = p.ShouldRetireCache.ShouldRetire(p.ConfigDigest)
	if err != nil {
		// Best-effort: retirement is decided by a quorum of votes, so
		// abstain rather than failing the round.
		obs.ShouldRetire = false
		p.Logger.Errorw("Failed to fetch shouldRetire from cache, not voting to retire this round", "stage", "Observation", "seqNr", seqNr, "err", err)
	}

	p.voteOnChannels(&obs, state)

	streams := observableStreams(state)

	// Stream values are gathered asynchronously by the blob pump and are always
	// carried by a blob, never inline. Publish this round's context, then pick up
	// whatever the pump has ready; a round that finds nothing usable emits an
	// observation carrying only votes and its timestamp. Missing values cost the
	// affected streams that round's aggregate (which needs >F values), not the
	// round itself.
	var handles [][]byte
	var snap *blobSnapshot
	// A nil pump means stream values were never wired up (or the plugin was built
	// without the factory); rounds that observe no streams have nothing for the
	// pump to gather, so neither publishes input nor consumes a snapshot.
	if p.pump != nil && len(streams) > 0 {
		p.pump.SetInput(pumpInput{streams: streams, seqNr: seqNr, lifeCycleStage: state.lifeCycleStage})

		var reason string
		if snap, reason = p.pump.Take(seqNr); snap != nil {
			handles = append(handles, snap.blobHandleBytes)
		} else {
			p.Logger.Debugw("No usable stream-value snapshot for this round", "stage", "Observation", "seqNr", seqNr, "reason", reason, "misses", p.pump.Misses(), "cycles", p.pump.Cycles(), "reuses", p.pump.Reuses())
		}
	}

	obsTSNanos := time.Now().UnixNano()
	if obsTSNanos < 0 {
		return nil, fmt.Errorf("negative observation timestamps are not supported, got: %d", obsTSNanos)
	}
	obs.ObservationTimestampNanoseconds = uint64(obsTSNanos)

	// Advertised every round: a statement about this binary, not about the
	// round or about what this node wants admitted.
	// voteOnChannels above is deliberately unaware of p.ReportCodecs: whether a
	// channel can be encoded DON-wide is decided from these advertisements in
	// the state transition, not locally per voter.
	obs.SupportedReportFormats = supportedReportFormats(p.ReportCodecs, p.SigningFamilies)

	return encodeObservation(obs, handles)
}

// supportedReportFormats lists the report formats this node can encode, taken
// from the codecs it was constructed with, and the signing families it can
// sign a bundle of. Truncated to the advertisable limit so the observation
// stays within its size budget; a real codec map is far smaller than the
// limit, so this never fires in practice.
func supportedReportFormats(codecs map[llotypes.ReportFormat]protocol.ReportCodec, families map[llotypes.ReportFormat]struct{}) map[llotypes.ReportFormat]struct{} {
	sorted := make([]llotypes.ReportFormat, 0, len(codecs)+len(families))
	for format := range codecs {
		sorted = append(sorted, format)
	}
	for family := range families {
		if protocol.IsMerkleFamily(family) {
			sorted = append(sorted, family)
		}
	}
	// Truncation must not depend on map iteration order: every node with the
	// same codecs has to advertise the same set.
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	if len(sorted) > protocol.MaxObservationSupportedReportFormatsLength {
		sorted = sorted[:protocol.MaxObservationSupportedReportFormatsLength]
	}
	out := make(map[llotypes.ReportFormat]struct{}, len(sorted))
	for _, format := range sorted {
		out[format] = struct{}{}
	}
	return out
}

// observableStreams lists the streams a round should observe: every stream of
// every live channel, minus calculated streams (which are derived in StateTransition)
// and history backfill channels (values come from their opts, not observed).
func observableStreams(state *kvState) []llotypes.StreamID {
	if len(state.channelDefinitions) == 0 {
		return nil
	}
	seen := make(map[llotypes.StreamID]struct{})
	streams := make([]llotypes.StreamID, 0, len(state.channelDefinitions))
	for _, cd := range state.channelDefinitions {
		if cd.Tombstone || cd.ReportFormat == llotypes.ReportFormatHistoryBackfill {
			continue
		}
		for _, strm := range cd.Streams {
			if strm.Aggregator == llotypes.AggregatorCalculated {
				continue
			}
			if _, dup := seen[strm.StreamID]; dup {
				continue
			}
			seen[strm.StreamID] = struct{}{}
			streams = append(streams, strm.StreamID)
		}
	}
	return streams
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

// voteOnPredecessorConfig populates obs.PredecessorSigners / obs.PredecessorF
// with the predecessor's signer set from the node-local retirement report
// cache, so the DON can agree on it for the round.
//
// Verifying an attested predecessor retirement report needs that signer set.
// Reading it from the local cache inside the state transition would fork the
// state, because the config poller fills the cache asynchronously and a lagging
// node reaches a different verdict from one that is caught up. Voting on it
// here moves the node-local read into the observation, where oracles are
// allowed to differ, and leaves the state transition reading only the round's
// replicated observations.
//
// Only called when this observation carries an attested retirement report, so
// the vote rides only the rounds where a promotion is possible.
func (p *Plugin) voteOnPredecessorConfig(obs *Observation, seqNr uint64) {
	signers, f, exists := p.PredecessorRetirementReportCache.PredecessorConfig(*p.PredecessorConfigDigest)
	if !exists {
		p.Logger.Warnw("Predecessor config not in the local cache yet, not voting on it this round", "stage", "Observation", "seqNr", seqNr, "predecessorConfigDigest", *p.PredecessorConfigDigest)
		return
	}
	if len(signers) == 0 {
		p.Logger.Errorw("Local predecessor config has an empty signer set, not voting on it", "stage", "Observation", "seqNr", seqNr)
		return
	}
	if err := validatePredecessorConfig(signers, uint32(f)); err != nil {
		p.Logger.Errorw("Local predecessor config is unusable, not voting on it", "stage", "Observation", "seqNr", seqNr, "err", err)
		return
	}
	obs.PredecessorSigners = signers
	obs.PredecessorF = f
}

// voteOnChannels populates obs.RemoveChannelIDs / obs.UpdateChannelDefinitions
// by comparing the desired channel definitions against current KV state.
//
// ChannelDefinitionCache.Definitions(committed) is a reconciliation, not a
// snapshot of a file: the shipped onchain cache merges what it has fetched into
// the committed set it is handed and returns the result, so the desired set is
// normally the committed one plus additions and changes. It deletes nothing
// implicitly.
//
//   - before anything has been fetched, and after a fetch error, a poll that
//     saw nothing, or a stale event, it returns the committed set unchanged. A
//     source it cannot read produces no opinion rather than a removal;
//   - the merge is upsert-only. A channel missing from a newly fetched file is
//     preserved, not dropped. Removal is explicit: the owner marks the channel
//     with Tombstone, which is a definition change like any other;
//   - the single deletion path is reaping an already tombstoned channel, once
//     the owner omits it from a later file. So a channel leaves the committed
//     set only after the DON has already agreed it is a tombstone.
//
// This function enforces the same rule rather than assume it, because the
// contract does not require it. Definitions may be implemented by anything, and
// the static cache shipped for benchmarks and the dummy relayer ignores the
// committed set entirely and returns its configured JSON verbatim. So the
// desired set is one node's opinion, votes decide, and an absent channel only
// means "remove" when it is already a committed tombstone. Removing a live
// channel with the static cache takes a tombstone first, as it does onchain.
func (p *Plugin) voteOnChannels(obs *Observation, state *kvState) {
	obs.RemoveChannelIDs = map[llotypes.ChannelID]struct{}{}

	expectedChannelDefs := p.ChannelDefinitionCache.Definitions(state.channelDefinitions)

	// Only tombstoned channels are removal candidates. A live channel missing
	// from the desired set is not read as "remove": a cache that returns a
	// partial set, before it has loaded or from a source it could not read,
	// would otherwise get those channels removed, since every node would vote
	// the same way from the same input. Removal stays a two step decision: the
	// DON first agrees on the tombstone, then on dropping it. Reaping only
	// shrinks the committed set, so it is voted on even when the desired set
	// fails verification.
	removable := llotypes.ChannelDefinitions{}
	for channelID, cd := range state.channelDefinitions {
		if cd.Tombstone {
			removable[channelID] = cd
		}
	}

	removeChannelDefinitions := protocol.SubtractChannelDefinitions(removable, expectedChannelDefs, protocol.MaxObservationRemoveChannelIDsLength)
	for channelID := range removeChannelDefinitions {
		obs.RemoveChannelIDs[channelID] = struct{}{}
	}

	admissible, skipped, err := admissibleChannelDefinitions(p.ReportCodecs, state.channelDefinitions, expectedChannelDefs, p.ChannelAnalysisCache)
	if len(skipped) > 0 {
		p.Logger.Errorw("ChannelDefinitionCache.Definitions has inadmissible channels, not voting for them", "channelIDs", sortedChannelIDSet(skipped))
	}
	if err != nil {
		// Don't halt on an invalid channel-definitions file; just don't vote
		// for any update.
		p.Logger.Errorw("ChannelDefinitionCache.Definitions is invalid", "err", err)
		return
	}
	obs.UpdateChannelDefinitions = channelUpdateVotes(state.channelDefinitions, admissible)
}

// admissibleChannelDefinitions returns expected with every channel that fails
// admission reverted to its committed definition, or dropped if it has none,
// together with the channels it reverted. Only the channels being added or
// changed are held to the admission-only checks; the ones already committed
// are not, or a grandfathered channel would freeze channel voting entirely.
//
// Reverting a channel can expose a finding against another one, such as a
// history backfill channel whose target was reverted, so the result is
// verified once more and rejected as a whole if it still fails. An error means
// no update is admissible.
func admissibleChannelDefinitions(codecs map[llotypes.ReportFormat]protocol.ReportCodec, committed, expected llotypes.ChannelDefinitions, cache *protocol.ChannelAnalysisCache) (llotypes.ChannelDefinitions, map[llotypes.ChannelID]struct{}, error) {
	admitting := protocol.ChangedChannelIDs(committed, expected)
	skipped, err := protocol.InadmissibleChannelIDsWithCache(codecs, expected, admitting, cache)
	if err != nil || len(skipped) == 0 {
		return expected, skipped, err
	}

	// expected may share its backing map with the committed set.
	admissible := cloneChannelDefinitions(expected)
	for channelID := range skipped {
		if prev, ok := committed[channelID]; ok {
			admissible[channelID] = prev
		} else {
			delete(admissible, channelID)
		}
	}

	admitting = protocol.ChangedChannelIDs(committed, admissible)
	rest, err := protocol.InadmissibleChannelIDsWithCache(codecs, admissible, admitting, cache)
	if err == nil && len(rest) > 0 {
		err = fmt.Errorf("channels %v fail admission once channels %v are withheld", sortedChannelIDSet(rest), sortedChannelIDSet(skipped))
	}
	if err != nil {
		return nil, skipped, err
	}
	return admissible, skipped, nil
}

// channelUpdateVotes returns the channels in expected that are new or changed
// against committed, in channel ID order, up to
// MaxObservationUpdateChannelDefinitionsLength channels and
// maxObservationUpdateChannelDefinitionsBytes encoded bytes. Admission bounds
// a single definition well below the byte budget, so the first change always
// fits, and the rest are voted on in later rounds.
func channelUpdateVotes(committed, expected llotypes.ChannelDefinitions) llotypes.ChannelDefinitions {
	updates := make(llotypes.ChannelDefinitions)
	expectedChannelIDs := maps.Keys(expected)
	sortChannelIDs(expectedChannelIDs)
	size := 0
	for _, channelID := range expectedChannelIDs {
		prev, exists := committed[channelID]
		channelDefinition := expected[channelID]
		if exists && prev.Equals(channelDefinition) {
			continue
		}
		size += proto.Size(protocol.ChannelDefinitionToProto(channelDefinition))
		if size > maxObservationUpdateChannelDefinitionsBytes {
			break
		}
		updates[channelID] = channelDefinition
		if len(updates) >= protocol.MaxObservationUpdateChannelDefinitionsLength {
			break
		}
	}
	return updates
}

// ValidateObservation checks an observation is well-formed. Blob-referenced
// stream values are fetched so lengths can be validated.
func (p *Plugin) ValidateObservation(ctx context.Context, seqNr uint64, _ ocrtypes.AttributedQuery, ao ocrtypes.AttributedObservation, kvReader ocr3_1types.KeyValueStateReader, bf ocr3_1types.BlobFetcher) error {
	if seqNr < 1 {
		return fmt.Errorf("invalid SeqNr: %d", seqNr)
	} else if seqNr == 1 {
		if len(ao.Observation) != 0 {
			return fmt.Errorf("expected empty observation for first round, got: 0x%x", ao.Observation)
		}
		return nil
	}

	// A retired instance's state transition ignores observations, so there is
	// nothing to validate. Honest retired oracles send empty ones.
	stage, err := readLifecycle(kvReader)
	if err != nil {
		return fmt.Errorf("failed to load KV state: %w", err)
	}
	if stage == protocol.LifeCycleStageRetired {
		return nil
	}

	observation, err := p.fetchBlobsDecodeAndValidateObservation(ctx, seqNr, ao, bf)
	if err != nil {
		return err
	}

	// Only the baseline checks run here. A definition is installed on more than
	// f votes for its exact hash, so at least one honest oracle must have voted
	// for it, and an honest oracle only votes for what its own admission-time
	// verification accepted (see voteOnChannels). Repeating the admission-only
	// checks here would add nothing, and would make oracles running different
	// versions of those checks disagree on whether an observation is valid.
	// The set verified is the one this observation advocates: committed state
	// with its updates applied and its removals taken out.
	//
	// Whole-set budgets cannot be enforced per observation anyway, votes from
	// different oracles combine, and what gets committed is decided by the
	// per-hash threshold, not by any single observation. applyChannelVotes
	// enforces them on the merged set instead.
	defsForVerify := observation.UpdateChannelDefinitions
	if len(observation.UpdateChannelDefinitions) > 0 {
		state, serr := loadColdKVState(kvReader, p.ChannelCache)
		if serr != nil {
			return fmt.Errorf("failed to load KV state for channel definition validation: %w", serr)
		}
		merged := make(llotypes.ChannelDefinitions, len(state.channelDefinitions)+len(observation.UpdateChannelDefinitions))
		for id, def := range state.channelDefinitions {
			if _, removed := observation.RemoveChannelIDs[id]; removed {
				continue
			}
			merged[id] = def
		}
		for id, def := range observation.UpdateChannelDefinitions {
			merged[id] = def
		}
		defsForVerify = merged
	}
	// Unlike the committed-state check in Observation, this one stays fatal:
	// rejecting a peer observation is not a halt, and these checks are the only
	// thing standing between a proposer and a malformed committed definition.
	// Under version skew a stricter build rejects observations that carry
	// updates from a staler one, which costs update-voting liveness only. An
	// observation that votes no update has nothing to verify here, so rounds
	// themselves are unaffected.
	if err := protocol.VerifyChannelDefinitionsWithCache(p.ReportCodecs, defsForVerify, p.ChannelAnalysisCache.ReadOnly()); err != nil {
		return fmt.Errorf("UpdateChannelDefinitions is invalid: %w", err)
	}

	return nil
}

// fetchBlobsDecodeAndValidateObservation runs every observation check that
// needs no KV state: framing, blob fetch and decode, size limits, value types
// and the predecessor fields. ValidateObservation and StateTransition both
// call it, so the two cannot drift apart. The channel definition checks read
// KV state and stay in ValidateObservation.
//
// A blob fetch failure is returned wrapped in blobFetchError, so the caller
// can tell a node-local failure from a malformed observation.
func (p *Plugin) fetchBlobsDecodeAndValidateObservation(ctx context.Context, seqNr uint64, ao ocrtypes.AttributedObservation, bf ocr3_1types.BlobFetcher) (Observation, error) {
	observation, err := fetchBlobsAndDecodeObservation(ctx, ao.Observation, bf, p.BlobPayloads.round(seqNr))
	if err != nil {
		return Observation{}, fmt.Errorf("observation decode error: %w", err)
	}

	if p.PredecessorConfigDigest == nil && len(observation.AttestedPredecessorRetirement) != 0 {
		return Observation{}, errors.New("AttestedPredecessorRetirement is not empty even though this instance has no predecessor")
	}
	if p.PredecessorConfigDigest == nil && len(observation.PredecessorSigners) != 0 {
		return Observation{}, errors.New("PredecessorSigners is not empty even though this instance has no predecessor")
	}
	// The signer set is only ever needed to verify a report carried alongside
	// it, so a set without one is dead weight on the wire.
	if len(observation.PredecessorSigners) != 0 && len(observation.AttestedPredecessorRetirement) == 0 {
		return Observation{}, errors.New("PredecessorSigners is not empty even though this observation carries no AttestedPredecessorRetirement")
	}

	// A cycle cannot have started in a round that has not happened yet. The
	// lower bound is not checked: an old cycle is a stale contribution, which
	// is the state transition's call, not an invalid observation.
	if observation.CycleStartSeqNr > seqNr {
		return Observation{}, fmt.Errorf("stream values gathered for a future round: cycle start seqNr %d > %d", observation.CycleStartSeqNr, seqNr)
	}
	if len(observation.StreamValues) > protocol.MaxObservationStreamValuesLength {
		return Observation{}, fmt.Errorf("StreamValues is too long: %v vs %v", len(observation.StreamValues), protocol.MaxObservationStreamValuesLength)
	}
	return observation, nil
}

// ObservationQuorum uses the Byzantine quorum: at least 2f+1 observations,
// equal to it when n = 3f+1, and never more than n-f, so the honest oracles
// alone always reach it. For n > 3f+1 a round waits for more observations than
// 2f+1, so each stream gets more contributions.
func (p *Plugin) ObservationQuorum(ctx context.Context, seqNr uint64, _ ocrtypes.AttributedQuery, aos []ocrtypes.AttributedObservation, _ ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobFetcher) (bool, error) {
	return p.hasObservationQuorum(aos), nil
}

// hasObservationQuorum is the one quorum rule, shared by ObservationQuorum and
// the StateTransition invariant.
func (p *Plugin) hasObservationQuorum(aos []ocrtypes.AttributedObservation) bool {
	return quorumhelper.ObservationCountReachesObservationQuorum(quorumhelper.QuorumByzQuorum, p.N, p.F, aos)
}

// Committed is a no-op: LLO has no on-commit side effects, and Committed is not
// guaranteed to be called for every seqNr. Outcome telemetry is emitted from
// StateTransition, so there is nothing to do here.
func (p *Plugin) Committed(ctx context.Context, seqNr uint64, _ ocr3_1types.KeyValueStateReader) error {
	return nil
}

func (p *Plugin) ShouldAcceptAttestedReport(context.Context, uint64, ocr3types.ReportWithInfo[llotypes.ReportInfo]) (bool, error) {
	return true, nil
}

func (p *Plugin) ShouldTransmitAcceptedReport(context.Context, uint64, ocr3types.ReportWithInfo[llotypes.ReportInfo]) (bool, error) {
	return true, nil
}

func (p *Plugin) Close() error {
	p.ExpressionPins.Release()
	if p.attributedObservationTelemeter != nil {
		p.attributedObservationTelemeter.Close()
	}
	if p.pump != nil && !p.pump.Close() {
		return fmt.Errorf("blob pump did not stop within %s", p.pump.closeTimeout)
	}
	return nil
}
