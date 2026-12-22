package llo

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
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
	// RetirementReportCodec encodes the retirement report. The factory sets
	// the compact codec: v31 reports have no JSON readers to keep, and every
	// codec reads both forms, so a successor of either version reads them.
	RetirementReportCodec protocol.RetirementReportCodec
	// ReportCodecs must not change after construction: ChannelAnalysisCache
	// keys the facts derived from them by definition alone.
	ReportCodecs map[llotypes.ReportFormat]protocol.ReportCodec
	DonID        uint32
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

	// limits, when set, replaces the default bounds (see pluginLimits).
	limits *pluginLimits
	// voteVerdicts memoizes ValidateObservation's verdict on each distinct
	// channel vote. May be nil, in which case every vote is verified.
	voteVerdicts *voteVerdicts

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

	// canonical remembers each channel's canonical opts from the last round,
	// see canonicalOpts.
	canonical canonicalOptsMemo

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
	if badChannels, verifyErr := protocol.UnverifiableChannelIDsWithin(p.ReportCodecs, state.channelDefinitions, p.ChannelAnalysisCache, p.setLimits()); len(badChannels) > 0 || verifyErr != nil {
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
	obs.SupportedReportFormats = supportedReportFormats(p.ReportCodecs)

	return encodeObservation(obs, handles)
}

// supportedReportFormats lists the report formats this node can encode, taken
// from the codecs it was constructed with. Truncated to the advertisable bound
// so the observation stays within its size budget; a real codec map is far
// smaller than the bound, so this never fires in practice.
func supportedReportFormats(codecs map[llotypes.ReportFormat]protocol.ReportCodec) map[llotypes.ReportFormat]struct{} {
	sorted := make([]llotypes.ReportFormat, 0, len(codecs))
	for format := range codecs {
		sorted = append(sorted, format)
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

	expectedChannelDefs := p.canonical.canonicalOpts(state.channelDefinitions, p.ChannelDefinitionCache.Definitions(state.channelDefinitions))
	// A channel in neither set is gone. One only in the expected set is
	// pending, and analyzed below every round until it is voted in: dropping
	// it would redo that work each round, for every pending channel.
	p.ChannelAnalysisCache.Prune(state.channelDefinitions, expectedChannelDefs)

	// Only tombstoned channels are removal candidates. A live channel missing
	// from the desired set is not read as "remove": a cache that returns a
	// partial set, before it has loaded or from a source it could not read,
	// would otherwise get those channels removed, since every node would vote
	// the same way from the same input. Removal stays a two step decision: the
	// DON first agrees on the tombstone, then on dropping it. Reaping only
	// shrinks the committed set, so it is voted on even when the desired set
	// fails verification.
	//
	// A tombstone that a live backfill still targets is kept: removing it
	// leaves the backfill matching nothing, so applyChannelVotes refuses it,
	// and a vote that carries it fails verification with every update in it.
	// It goes once the backfill moves or is tombstoned.
	targeted := map[llotypes.ChannelID]struct{}{}
	for _, cd := range state.channelDefinitions {
		if cd.Tombstone || cd.ReportFormat != llotypes.ReportFormatHistoryBackfill {
			continue
		}
		if opts, err := protocol.ParseHistoryBackfillOpts(cd.Opts); err == nil {
			targeted[opts.TargetChannelID] = struct{}{}
		}
	}
	removable := llotypes.ChannelDefinitions{}
	for channelID, cd := range state.channelDefinitions {
		if _, ok := targeted[channelID]; cd.Tombstone && !ok {
			removable[channelID] = cd
		}
	}

	removeChannelDefinitions := protocol.SubtractChannelDefinitions(removable, expectedChannelDefs, maxObservationChannelRemovals)
	for channelID := range removeChannelDefinitions {
		obs.RemoveChannelIDs[channelID] = struct{}{}
	}

	admissible, skipped, err := admissibleChannelDefinitions(p.ReportCodecs, state.channelDefinitions, expectedChannelDefs, p.ChannelAnalysisCache, p.setLimits())
	if len(skipped) > 0 {
		p.Logger.Errorw("ChannelDefinitionCache.Definitions has inadmissible channels, not voting for them", "channelIDs", sortedChannelIDSet(skipped))
	}
	if err != nil {
		// Don't halt on an invalid channel-definitions file; just don't vote
		// for any update.
		p.Logger.Errorw("ChannelDefinitionCache.Definitions is invalid", "err", err)
		return
	}
	// A vote whose changes are all held back is the same next round, and the
	// changes after it in the desired set are never voted. Vote again as if
	// the held changes were not desired, a few times.
	candidates, revoting := admissible, false
	var updates llotypes.ChannelDefinitions
	held := map[llotypes.ChannelID]struct{}{}
	for range maxHeldRevotes {
		var h map[llotypes.ChannelID]struct{}
		updates, h = verifiableChannelUpdates(p.ReportCodecs, state.channelDefinitions, obs.RemoveChannelIDs, channelUpdateVotes(state.channelDefinitions, candidates, p.voteCaps()), p.ChannelAnalysisCache, p.setLimits())
		maps.Copy(held, h)
		if len(updates) > 0 || len(h) == 0 {
			break
		}
		if !revoting {
			candidates, revoting = maps.Clone(admissible), true
		}
		for id := range h {
			if cd, ok := state.channelDefinitions[id]; ok {
				candidates[id] = cd
			} else {
				delete(candidates, id)
			}
		}
	}
	if len(held) > 0 {
		p.Logger.Debugw("Holding back channel updates that would fail verification without channels outside this vote", "channelIDs", sortedChannelIDSet(held))
	}
	if len(updates) == 0 {
		// The same inputs give the same empty vote every round, so the
		// desired set will not be reached unless it changes.
		if pending := protocol.ChangedChannelIDs(state.channelDefinitions, admissible); len(pending) > 0 {
			p.Logger.Errorw("No pending channel updates fit the vote after dependency and budget checks", "channelIDs", sortedChannelIDSet(pending))
		}
	}
	obs.UpdateChannelDefinitions = updates
}

// canonicalOpts returns expected with each channel's opts in the form they read
// back from the committed set (see protocol.CanonicalOpts), so that opts the
// source writes another way do not read as a change and get voted for every
// round. Opts equal to the committed ones of the same report format are
// already in that form; under another format they may pack where they did
// not. expected is copied only if something changes.
func canonicalOpts(committed, expected llotypes.ChannelDefinitions) llotypes.ChannelDefinitions {
	return (*canonicalOptsMemo)(nil).canonicalOpts(committed, expected)
}

// canonicalOptsMemo keeps, per channel, the opts the source last wrote and
// their canonical form. A source that writes opts another way than they are
// stored does so every round, and the definition cache normally hands back
// the same slices, so comparing them is cheaper than the global memo's lookup,
// which hashes the opts under a lock.
type canonicalOptsMemo struct {
	mu sync.Mutex
	m  map[llotypes.ChannelID]canonicalOptsEntry
}

type canonicalOptsEntry struct {
	format    llotypes.ReportFormat
	source    []byte
	canonical []byte
}

func (c *canonicalOptsMemo) canonicalOpts(committed, expected llotypes.ChannelDefinitions) llotypes.ChannelDefinitions {
	if c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.m == nil {
			c.m = make(map[llotypes.ChannelID]canonicalOptsEntry)
		}
		if len(c.m) > len(expected) {
			for id := range c.m {
				if _, ok := expected[id]; !ok {
					delete(c.m, id)
				}
			}
		}
	}
	out, copied := expected, false
	for channelID, cd := range expected {
		if prev, ok := committed[channelID]; ok && prev.ReportFormat == cd.ReportFormat && bytes.Equal(prev.Opts, cd.Opts) {
			continue
		}
		var canonical []byte
		if e, ok := c.lookup(channelID); ok && e.format == cd.ReportFormat && bytes.Equal(e.source, cd.Opts) {
			canonical = e.canonical
		} else {
			canonical = protocol.CanonicalOpts(cd.ReportFormat, cd.Opts)
			if c != nil {
				c.m[channelID] = canonicalOptsEntry{cd.ReportFormat, cd.Opts, canonical}
			}
		}
		if bytes.Equal(canonical, cd.Opts) {
			continue
		}
		if !copied {
			out, copied = maps.Clone(expected), true
		}
		cd.Opts = canonical
		out[channelID] = cd
	}
	return out
}

func (c *canonicalOptsMemo) lookup(id llotypes.ChannelID) (canonicalOptsEntry, bool) {
	if c == nil {
		return canonicalOptsEntry{}, false
	}
	e, ok := c.m[id]
	return e, ok
}

// verifiableChannelUpdates trims updates until checkChannelVote, the check
// ValidateObservation applies, passes. It returns the trimmed updates and the
// channels it held back.
//
// The desired set passed admission as a whole, but a vote carries only a
// prefix of its changes, which can fail on its own. For example, a history
// backfill channel whose target sorts after the vote's last channel points at
// a channel that is not committed yet. Peers reject such an observation
// outright, stream values included. Honest oracles all vote the same prefix
// every round, so without this no observation would reach quorum and the DON
// would stop reporting until the desired set changed. Holding the dependent
// channel back lets the rest of the batch through. A later round votes it in
// together with its target.
//
// A committed backfill that fails once the vote applies is attributed to the
// update of its target. channelUpdateVotes votes such a target together with
// its backfills, but one of them can still be held back, for instance when it
// now targets a channel the vote does not carry.
//
// A whole-set budget the vote exceeds is attributed to no one update. A vote
// is a prefix of the changes, so it can hold half of a change that fits only
// whole, such as one of two channels moving to a new stream at the stream ID
// budget, and the same prefix comes back every round. Holding back the whole
// vote would starve every other change in it, so the updates that fit are
// kept instead (see fitWithinBudgets). Only a problem that remains once they
// alone are voted holds back every update.
func verifiableChannelUpdates(codecs map[llotypes.ReportFormat]protocol.ReportCodec, committed llotypes.ChannelDefinitions, removals map[llotypes.ChannelID]struct{}, updates llotypes.ChannelDefinitions, cache *protocol.ChannelAnalysisCache, limits protocol.SetLimits) (llotypes.ChannelDefinitions, map[llotypes.ChannelID]struct{}) {
	held := map[llotypes.ChannelID]struct{}{}
	for len(updates) > 0 {
		failing, err := checkChannelVote(codecs, committed, removals, updates, cache, limits)
		if err != nil {
			breaking := targetsOfBroken(committed, updates, err)
			if len(breaking) == 0 {
				fitting := fitWithinBudgets(codecs, committed, removals, updates, cache, limits)
				if len(fitting) == len(updates) {
					fitting = nil
				}
				for id := range updates {
					if _, ok := fitting[id]; !ok {
						held[id] = struct{}{}
					}
				}
				if len(fitting) == 0 {
					return llotypes.ChannelDefinitions{}, held
				}
				updates = fitting
				continue
			}
			maps.Copy(failing, breaking)
		}
		if len(failing) == 0 {
			return updates, held
		}
		trimmed := make(llotypes.ChannelDefinitions, len(updates))
		for id, def := range updates {
			if _, bad := failing[id]; bad {
				held[id] = struct{}{}
			} else {
				trimmed[id] = def
			}
		}
		updates = trimmed
	}
	return updates, held
}

// fitWithinBudgets returns the updates that fit the whole-set budgets and the
// channel limit, taken a group at a time in channel ID order: a group is kept
// if it fits together with the groups kept before it. A group is the updates
// connected through history backfill targets, which pass verification only
// together. A group that doesn't fit is tried again without its backfills,
// then a channel at a time.
// Each group is measured against the budget as it stands, so the cost grows
// with the vote, not with the vote times the set.
func fitWithinBudgets(codecs map[llotypes.ReportFormat]protocol.ReportCodec, committed llotypes.ChannelDefinitions, removals map[llotypes.ChannelID]struct{}, updates llotypes.ChannelDefinitions, cache *protocol.ChannelAnalysisCache, limits protocol.SetLimits) llotypes.ChannelDefinitions {
	base := make(llotypes.ChannelDefinitions, len(committed))
	for id, def := range committed {
		if _, removed := removals[id]; !removed {
			base[id] = def
		}
	}
	budget := protocol.NewChannelDefinitionsBudget(codecs, base, cache, limits)
	channels := len(base)
	fitting := llotypes.ChannelDefinitions{}
	fits := func(group []llotypes.ChannelID) bool {
		changes := make([]protocol.ChannelChange, 0, len(group))
		added := 0
		for _, id := range group {
			change := protocol.ChannelChange{ChannelID: id, Next: updates[id]}
			if prev, ok := base[id]; ok {
				change.Prev = &prev
			} else {
				added++
			}
			changes = append(changes, change)
		}
		if channels+added > limits.MaxChannels || !budget.ReplaceAll(changes) {
			return false
		}
		channels += added
		for _, id := range group {
			fitting[id] = updates[id]
		}
		return true
	}
	for _, group := range backfillGroups(base, updates) {
		if fits(group) {
			continue
		}
		// Members can go in without the rest of their group: a target without
		// its new backfills, or a channel leaving the group, such as a
		// backfill turned live. One that needs the others fails verification
		// next and is held back.
		targets := slices.DeleteFunc(slices.Clone(group), func(id llotypes.ChannelID) bool {
			return updates[id].ReportFormat == llotypes.ReportFormatHistoryBackfill
		})
		if len(targets) > 0 && len(targets) < len(group) && fits(targets) {
			continue
		}
		for _, id := range group {
			fits([]llotypes.ChannelID{id})
		}
	}
	return fitting
}

// backfillGroups partitions updates into the sets connected by a history
// backfill's target, as committed or as updated, each sorted, in order of
// their first channel ID.
func backfillGroups(committed, updates llotypes.ChannelDefinitions) [][]llotypes.ChannelID {
	parent := make(map[llotypes.ChannelID]llotypes.ChannelID, len(updates))
	var find func(llotypes.ChannelID) llotypes.ChannelID
	find = func(id llotypes.ChannelID) llotypes.ChannelID {
		if parent[id] == id {
			return id
		}
		root := find(parent[id])
		parent[id] = root
		return root
	}
	for id := range updates {
		parent[id] = id
	}
	join := func(id llotypes.ChannelID, cd llotypes.ChannelDefinition) {
		if cd.ReportFormat != llotypes.ReportFormatHistoryBackfill {
			return
		}
		opts, err := protocol.ParseHistoryBackfillOpts(cd.Opts)
		if err != nil {
			return
		}
		if _, ok := updates[opts.TargetChannelID]; ok {
			parent[find(id)] = find(opts.TargetChannelID)
		}
	}
	for id, cd := range updates {
		join(id, cd)
		if prev, ok := committed[id]; ok {
			join(id, prev)
		}
	}
	byRoot := map[llotypes.ChannelID][]llotypes.ChannelID{}
	for id := range updates {
		root := find(id)
		byRoot[root] = append(byRoot[root], id)
	}
	groups := make([][]llotypes.ChannelID, 0, len(byRoot))
	for _, group := range byRoot {
		sortChannelIDs(group)
		groups = append(groups, group)
	}
	slices.SortFunc(groups, func(a, b []llotypes.ChannelID) int { return cmp.Compare(a[0], b[0]) })
	return groups
}

// checkChannelVote verifies the set a vote advocates: the committed set with
// the updates applied and the removals taken out. Only the findings the vote
// adds count against it. It returns the updated channels that fail
// verification in that set. It returns an error for a new finding that
// implicates no updated channel, such as a committed channel that fails only
// once the vote applies, or a whole-set finding the committed set does not
// have.
//
// A finding already present in the committed set is not caused by the vote.
// Rejecting the vote for it would reject every observation that carries
// updates until the committed set changes, which itself takes votes. A
// committed set can fail verification when a newer build rejects a channel
// an older one committed, or when votes from oracles with different desired
// sets commit a history backfill channel without its target.
func checkChannelVote(codecs map[llotypes.ReportFormat]protocol.ReportCodec, committed llotypes.ChannelDefinitions, removals map[llotypes.ChannelID]struct{}, updates llotypes.ChannelDefinitions, cache *protocol.ChannelAnalysisCache, limits protocol.SetLimits) (map[llotypes.ChannelID]struct{}, error) {
	merged := make(llotypes.ChannelDefinitions, len(committed)+len(updates))
	for id, def := range committed {
		if _, removed := removals[id]; !removed {
			merged[id] = def
		}
	}
	for id, def := range updates {
		merged[id] = def
	}
	implicated, setErr := protocol.UnverifiableChannelIDsWithin(codecs, merged, cache, limits)
	if setErr == nil && len(implicated) == 0 {
		return nil, nil
	}
	before, beforeSetErr := protocol.UnverifiableChannelIDsWithin(codecs, committed, cache, limits)

	failing := map[llotypes.ChannelID]struct{}{}
	var broken []llotypes.ChannelID
	for id := range implicated {
		if _, updated := updates[id]; updated {
			failing[id] = struct{}{}
		} else if _, already := before[id]; !already {
			broken = append(broken, id)
		}
	}
	if len(broken) > 0 {
		sortChannelIDs(broken)
		return failing, brokenChannelsError{broken}
	}
	if setErr != nil && beforeSetErr == nil {
		return failing, setErr
	}
	return failing, nil
}

// brokenChannelsError is checkChannelVote's finding that committed channels
// fail verification only once the vote applies.
type brokenChannelsError struct{ channelIDs []llotypes.ChannelID }

func (e brokenChannelsError) Error() string {
	return fmt.Sprintf("committed channels %v fail verification once the vote applies", e.channelIDs)
}

// targetsOfBroken returns the updated targets of the committed backfills err
// names, or nil unless err is a brokenChannelsError whose every channel is
// such a backfill.
func targetsOfBroken(committed, updates llotypes.ChannelDefinitions, err error) map[llotypes.ChannelID]struct{} {
	var broken brokenChannelsError
	if !errors.As(err, &broken) {
		return nil
	}
	targets := make(map[llotypes.ChannelID]struct{}, len(broken.channelIDs))
	for _, id := range broken.channelIDs {
		cd := committed[id]
		if cd.ReportFormat != llotypes.ReportFormatHistoryBackfill {
			return nil
		}
		opts, err := protocol.ParseHistoryBackfillOpts(cd.Opts)
		if err != nil {
			return nil
		}
		if _, updated := updates[opts.TargetChannelID]; !updated {
			return nil
		}
		targets[opts.TargetChannelID] = struct{}{}
	}
	return targets
}

// channelVoteVerdict returns ValidateObservation's verdict on a vote. It is
// nil when checkChannelVote passes the vote. Otherwise it is the error
// checkChannelVote returned or, failing that, the verification errors of the
// failing updated channels, each verified alone, in channel ID order.
func (p *Plugin) channelVoteVerdict(committed llotypes.ChannelDefinitions, removals map[llotypes.ChannelID]struct{}, updates llotypes.ChannelDefinitions) error {
	cache := p.ChannelAnalysisCache.ReadOnly()
	failing, err := checkChannelVote(p.ReportCodecs, committed, removals, updates, cache, p.setLimits())
	if err == nil && len(failing) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	ids := make([]llotypes.ChannelID, 0, len(failing))
	for id := range failing {
		ids = append(ids, id)
	}
	sortChannelIDs(ids)
	var merr error
	for _, id := range ids {
		if verr := protocol.VerifyChannelDefinitionsWithCache(p.ReportCodecs, llotypes.ChannelDefinitions{id: updates[id]}, cache); verr != nil {
			merr = errors.Join(merr, verr)
		}
	}
	if merr == nil {
		merr = fmt.Errorf("channels %v fail verification once the vote applies", ids)
	}
	return merr
}

// admissibleChannelDefinitions returns expected with every channel that fails
// admission reverted to its committed definition, or dropped if it has none,
// together with the channels it reverted. Only the channels being added or
// changed are held to the admission-only checks; the ones already committed
// are not, or a grandfathered channel would freeze channel voting entirely.
//
// Reverting a channel can expose a finding against another one, such as a
// history backfill channel whose target was reverted, so that one is reverted
// too, until the result verifies. An error means no update is admissible.
func admissibleChannelDefinitions(codecs map[llotypes.ReportFormat]protocol.ReportCodec, committed, expected llotypes.ChannelDefinitions, cache *protocol.ChannelAnalysisCache, limits protocol.SetLimits) (llotypes.ChannelDefinitions, map[llotypes.ChannelID]struct{}, error) {
	admitting := protocol.ChangedChannelIDs(committed, expected)
	skipped, err := protocol.InadmissibleChannelIDsWithin(codecs, expected, admitting, cache, limits)
	if err != nil || len(skipped) == 0 {
		return expected, skipped, err
	}

	// expected may share its backing map with the committed set.
	admissible := cloneChannelDefinitions(expected)
	withheld := map[llotypes.ChannelID]struct{}{}
	// Each pass withholds at least one more changed channel, so this ends by
	// the time every change is withheld and the committed set is left.
	for len(skipped) > 0 {
		for channelID := range skipped {
			withheld[channelID] = struct{}{}
			if prev, ok := committed[channelID]; ok {
				admissible[channelID] = prev
			} else {
				delete(admissible, channelID)
			}
		}
		admitting = protocol.ChangedChannelIDs(committed, admissible)
		if skipped, err = protocol.InadmissibleChannelIDsWithin(codecs, admissible, admitting, cache, limits); err != nil {
			return nil, withheld, err
		}
	}
	return admissible, withheld, nil
}

// channelUpdateVotes returns the channels in expected that are new or changed
// against committed, up to caps.updates channels, caps.bytes encoded bytes and
// caps.opts bytes of opts. The rest are voted on in later rounds.
//
// The only check between channels is a history backfill's against its
// target, so a change can need another one in the same vote in two ways. A
// target whose change breaks a committed backfill, such as a change of its
// streams, needs that backfill's new definition. A backfill that fails
// against its target as committed needs the target's new definition. A
// change goes in with every change it needs, directly or through others, or
// waits for a later round if they don't all fit; the changes after it still
// go in. By then some of what it needed may be committed, and it goes in with
// less.
//
// Channels other than history backfills go first, in channel ID order, then
// the backfills. A backfill whose target is not committed fails every peer's
// check without the target, so if backfills went first they could fill the
// vote with changes verifiableChannelUpdates holds back, and the vote would
// carry nothing and repeat every round.
func channelUpdateVotes(committed, expected llotypes.ChannelDefinitions, caps voteCaps) llotypes.ChannelDefinitions {
	expectedChannelIDs := maps.Keys(expected)
	sortChannelIDs(expectedChannelIDs)
	changed := make(map[llotypes.ChannelID]struct{})
	for _, channelID := range expectedChannelIDs {
		if prev, exists := committed[channelID]; !exists || !prev.Equals(expected[channelID]) {
			changed[channelID] = struct{}{}
		}
	}
	// changedTargetOf returns the target of backfill cd if the target changes.
	// Opts that don't parse fail admission before this, so such a backfill
	// goes in alone and verification decides.
	changedTargetOf := func(cd llotypes.ChannelDefinition, self llotypes.ChannelID) (llotypes.ChannelID, bool) {
		if cd.Tombstone || cd.ReportFormat != llotypes.ReportFormatHistoryBackfill {
			return 0, false
		}
		opts, err := protocol.ParseHistoryBackfillOpts(cd.Opts)
		if err != nil || opts.TargetChannelID == self {
			return 0, false
		}
		_, ok := changed[opts.TargetChannelID]
		return opts.TargetChannelID, ok
	}
	// An omitted backfill stays live until it is tombstoned. Skip any
	// target change it blocks before spending vote space on it.
	if len(changed) > 0 {
		for id, cd := range committed {
			if _, listed := expected[id]; listed {
				continue
			}
			if target, ok := changedTargetOf(cd, id); ok && !matchesTarget(cd, target, expected) && matchesTarget(cd, target, committed) {
				delete(changed, target)
			}
		}
	}
	needs := make(map[llotypes.ChannelID][]llotypes.ChannelID)
	for _, channelID := range expectedChannelIDs {
		if _, ok := changed[channelID]; !ok {
			continue
		}
		if prev, exists := committed[channelID]; exists {
			if target, ok := changedTargetOf(prev, channelID); ok && !matchesTarget(prev, target, expected) {
				needs[target] = append(needs[target], channelID)
			}
		}
		cd := expected[channelID]
		if target, ok := changedTargetOf(cd, channelID); ok && !matchesTarget(cd, target, committed) {
			needs[channelID] = append(needs[channelID], target)
		}
	}

	updates := make(llotypes.ChannelDefinitions)
	size, optsSize := 0, 0
	sizes := make(map[llotypes.ChannelID]int)
	sizeOf := func(channelID llotypes.ChannelID) int {
		n, ok := sizes[channelID]
		if !ok {
			n = proto.Size(protocol.ChannelDefinitionToPackedProto(expected[channelID]))
			sizes[channelID] = n
		}
		return n
	}
	// unfit holds the changes that did not fit with what they need. The vote
	// only grows, so they don't fit later in this call either, and neither
	// does a change that needs one of them. Without this every change of a
	// group too large for any vote would walk the whole group again.
	unfit := make(map[llotypes.ChannelID]struct{})
	// seen[id] == pass marks the channels the current group already holds.
	seen := make(map[llotypes.ChannelID]int)
	pass := 0
	// add votes channelID with everything it needs that the vote does not
	// carry yet, if all of it fits.
	add := func(channelID llotypes.ChannelID) {
		pass++
		group := []llotypes.ChannelID{channelID}
		seen[channelID] = pass
		groupSize, groupOpts := sizeOf(channelID), len(expected[channelID].Opts)
		fits := func() bool {
			return len(updates)+len(group) <= caps.updates &&
				size+groupSize <= caps.bytes &&
				optsSize+groupOpts <= caps.opts
		}
		for i := 0; i < len(group) && fits(); i++ {
			for _, needed := range needs[group[i]] {
				if _, voted := updates[needed]; voted || seen[needed] == pass {
					continue
				}
				if _, ok := unfit[needed]; ok {
					unfit[channelID] = struct{}{}
					return
				}
				seen[needed] = pass
				group = append(group, needed)
				groupSize += sizeOf(needed)
				groupOpts += len(expected[needed].Opts)
			}
		}
		if !fits() {
			unfit[channelID] = struct{}{}
			return
		}
		for _, id := range group {
			updates[id] = expected[id]
		}
		size += groupSize
		optsSize += groupOpts
	}
	for _, backfills := range []bool{false, true} {
		for _, channelID := range expectedChannelIDs {
			if len(updates) >= caps.updates {
				return updates
			}
			if _, ok := changed[channelID]; !ok {
				continue
			}
			if _, voted := updates[channelID]; voted {
				continue
			}
			if (expected[channelID].ReportFormat == llotypes.ReportFormatHistoryBackfill) == backfills {
				add(channelID)
			}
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
	// with its updates applied and its removals taken out. Only the findings
	// the vote adds count against it (see checkChannelVote).
	//
	// Whole-set budgets cannot be enforced per observation anyway, votes from
	// different oracles combine, and what gets committed is decided by the
	// per-hash threshold, not by any single observation. applyChannelVotes
	// enforces them on the merged set instead.
	//
	// Unlike the committed-state check in Observation, this one stays fatal:
	// these checks are the only thing standing between a proposer and a
	// malformed committed definition. Rejecting an observation drops its
	// stream values too, so a check that honest oracles' votes can fail would
	// stop reporting. voteOnChannels therefore runs the same check on its own
	// vote first.
	// Under version skew a stricter build still rejects updates a staler one
	// accepts. An observation that votes no update has nothing to verify here.
	if len(observation.UpdateChannelDefinitions) == 0 {
		return nil
	}
	state, err := loadColdKVState(kvReader, p.ChannelCache)
	if err != nil {
		return fmt.Errorf("failed to load KV state for channel definition validation: %w", err)
	}
	key := voteVerdictKeyFor(state.channelStateSeqNr, observation.RemoveChannelIDs, observation.UpdateChannelDefinitions)
	verdict, ok := p.voteVerdicts.get(key)
	if !ok {
		verdict = p.channelVoteVerdict(state.channelDefinitions, observation.RemoveChannelIDs, observation.UpdateChannelDefinitions)
		p.voteVerdicts.put(key, verdict)
	}
	if verdict != nil {
		return fmt.Errorf("UpdateChannelDefinitions is invalid: %w", verdict)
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
	if observation.streamCount() > protocol.MaxObservationStreamValuesLength {
		return Observation{}, fmt.Errorf("StreamValues is too long: %v vs %v", observation.streamCount(), protocol.MaxObservationStreamValuesLength)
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

// setLimits are the whole-set bounds v31 verifies definition sets against.
// v31 stores opts packed, so the opts budget counts packed bytes.
func (p *Plugin) setLimits() protocol.SetLimits {
	if p.limits != nil {
		return p.limits.set
	}
	return protocol.SetLimits{MaxChannels: protocol.MaxOutcomeChannelDefinitionsLength, PackedOpts: true}
}

// voteCaps bound what one observation votes for.
type voteCaps struct{ updates, bytes, opts int }

var defaultVoteCaps = voteCaps{updates: maxObservationChannelUpdates, bytes: maxObservationUpdateChannelDefinitionsBytes, opts: maxObservationVoteOptsBytes}

func (p *Plugin) voteCaps() voteCaps {
	if p.limits != nil {
		return p.limits.votes
	}
	return defaultVoteCaps
}

// pluginLimits replaces the bounds on the definition set and on votes, so that
// a test reaches them with a handful of channels. Smaller bounds than the
// defaults only: decoding still enforces the defaults.
type pluginLimits struct {
	set   protocol.SetLimits
	votes voteCaps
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
