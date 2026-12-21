package protocol

import (
	"errors"
	"fmt"
	"sort"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

// VerifyChannelDefinitions applies the checks that any definition set must
// satisfy, whether it is being admitted or has already been committed.
//
// Only the baseline checks run (see analyzeBaseline). The admission-only
// checks and the whole-set budgets they rely on would be discarded with no
// channel being admitted, so they are not computed.
func VerifyChannelDefinitions(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions) error {
	return analyzeBaseline(codecs, channelDefs, nil, LegacySetLimits).err(nil)
}

// VerifyChannelDefinitionsWithCache is VerifyChannelDefinitions, reading the
// Verify verdict from cache when it holds that exact definition. A miss is
// recorded only through a cache that records (see verifyErrFor). A nil cache
// reads nothing.
func VerifyChannelDefinitionsWithCache(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions, cache *ChannelAnalysisCache) error {
	return analyzeBaseline(codecs, channelDefs, cache, LegacySetLimits).err(nil)
}

// VerifyChannelDefinitionsForAdmission additionally applies the admission-only
// checks, restricted to admitting -- the channels being added or changed.
//
// The admission-only checks are the ones that reject a definition outright
// rather than merely stopping it from reporting: static expression analysis
// (ReportCodec implementations of AdmissionVerifier), calculated stream ID
// collisions, and feed ID uniqueness. Applying them to already-committed
// definitions would mean one grandfathered channel makes verification fail on
// every node, every round, which halts the protocol. Restricting them to
// admitting keeps the gate closed for anything new or changed while leaving
// what is already installed alone.
//
// A cross-definition check involves two channels and is reported against
// whichever of them is seen second, so such a finding is kept when either
// channel is in admitting.
//
// This is a local decision -- an oracle deciding what it is willing to vote for
// -- not a consensus-critical one, so oracles running different versions of the
// admission-only checks disagree only about what they vote for.
func VerifyChannelDefinitionsForAdmission(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions, admitting map[llotypes.ChannelID]struct{}) error {
	return verifyChannelDefinitions(codecs, channelDefs, admitting, nil)
}

// VerifyChannelDefinitionsForAdmissionWithCache is
// VerifyChannelDefinitionsForAdmission, memoizing the per-definition checks in
// cache. A nil cache memoizes nothing.
func VerifyChannelDefinitionsForAdmissionWithCache(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions, admitting map[llotypes.ChannelID]struct{}, cache *ChannelAnalysisCache) error {
	return verifyChannelDefinitions(codecs, channelDefs, admitting, cache)
}

// ChangedChannelIDs returns the IDs of the channels desired holds that current
// does not hold identically: the set being added or changed, which is the
// admitting set to verify against.
func ChangedChannelIDs(current, desired llotypes.ChannelDefinitions) map[llotypes.ChannelID]struct{} {
	changed := make(map[llotypes.ChannelID]struct{})
	for channelID, cd := range desired {
		if prev, exists := current[channelID]; exists && prev.Equals(cd) {
			continue
		}
		changed[channelID] = struct{}{}
	}
	return changed
}

// admissionFinding is an admission-only check failure, together with every
// channel it implicates, so that it can be filtered by the admitting set.
//
// A whole-set finding (a budget summed over every channel) implicates no
// particular channel: it is a property of the set as a whole, and the channels
// that made it exceed the budget are not distinguishable from the ones that did
// not. Such a finding sets wholeSet and applies whenever anything is being
// admitted, which is what stops a set already over budget from growing while
// leaving a set that is merely already over it alone.
type admissionFinding struct {
	channels []llotypes.ChannelID
	wholeSet bool
	err      error
}

func (f admissionFinding) appliesTo(admitting map[llotypes.ChannelID]struct{}) bool {
	if f.wholeSet {
		return len(admitting) > 0
	}
	for _, channelID := range f.channels {
		if _, ok := admitting[channelID]; ok {
			return true
		}
	}
	return false
}

// UnverifiableChannelIDs returns the channels of an already-committed
// definition set that fail a baseline check, so that a node can skip them
// instead of halting.
//
// Baseline checks are the ones every definition set must satisfy, admitted or
// committed, and VerifyChannelDefinitions reports them as a single error. That
// is the right answer on the admission path, where the set can simply be
// rejected.
// Committed state is replicated, so failing verification on every
// node would halt the DON with no way out, as the nodes would never vote
// to remove offending channels.
// For a DON where all participants share the same version this is unreachable,
// as ValidateObservation runs the same baseline checks over the merged set,
// but a version skew can make it reachable.
// Report the finding and carry on.
//
// Attributing the findings instead lets the caller drop just those channels and
// keep going, which is the same treatment InadmissibleChannelIDsWithCache gives
// the channels being admitted. The returned error carries the whole-set baseline findings, which
// implicate no particular channel and so cannot be skipped selectively.
func UnverifiableChannelIDs(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions) (map[llotypes.ChannelID]struct{}, error) {
	return UnverifiableChannelIDsWithCache(codecs, channelDefs, nil)
}

// UnverifiableChannelIDsWithCache is UnverifiableChannelIDs, memoizing the
// per-definition checks in cache. A nil cache memoizes nothing.
func UnverifiableChannelIDsWithCache(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions, cache *ChannelAnalysisCache) (map[llotypes.ChannelID]struct{}, error) {
	return UnverifiableChannelIDsWithin(codecs, channelDefs, cache, LegacySetLimits)
}

// SetLimits are the whole-set bounds that differ between plugin versions.
type SetLimits struct {
	// MaxChannels caps the number of channels.
	MaxChannels int
	// PackedOpts counts opts against MaxTotalOptsBytes at their stored size
	// (see StoredOptsSize), for a version that stores them packed.
	PackedOpts bool
	// MaxStreamIDs caps the unique stream IDs across the set. Zero means
	// MaxObservationStreamValuesLength, which every version observes; a test
	// sets less to reach the budget with a handful of channels.
	MaxStreamIDs int
}

func (l SetLimits) maxStreamIDs() int {
	if l.MaxStreamIDs == 0 {
		return MaxObservationStreamValuesLength
	}
	return l.MaxStreamIDs
}

// LegacySetLimits are the bounds of v30 and of the entry points that take
// none.
var LegacySetLimits = SetLimits{MaxChannels: MaxOutcomeChannelDefinitionsLength}

// UnverifiableChannelIDsWithin is UnverifiableChannelIDsWithCache within
// limits instead of LegacySetLimits.
func UnverifiableChannelIDsWithin(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions, cache *ChannelAnalysisCache, limits SetLimits) (map[llotypes.ChannelID]struct{}, error) {
	// Only baseline findings are reported, so the budget and the admission-only
	// checks are not computed.
	res := analyzeBaseline(codecs, channelDefs, cache, limits)
	ids := make(map[llotypes.ChannelID]struct{}, len(res.channelErrs))
	for channelID := range res.channelErrs {
		ids[channelID] = struct{}{}
	}
	return ids, res.setErr()
}

// InadmissibleChannelIDsWithCache returns the channels of admitting that any
// baseline or admission-only finding implicates, so that a node can withhold
// its vote for just those instead of for the whole set. Findings against
// channels outside admitting are left out: those are already committed, and
// UnverifiableChannelIDs reports them.
//
// The returned error carries the findings that implicate no particular channel,
// which cannot be withheld selectively. A whole-set budget only applies when
// something is being admitted, the same as in VerifyChannelDefinitionsForAdmission.
// The unique stream ID budget is reported only once no channel is implicated,
// since withholding an implicated channel may bring the set back within it.
//
// The per-definition checks are memoized in cache. A nil cache memoizes
// nothing.
func InadmissibleChannelIDsWithCache(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions, admitting map[llotypes.ChannelID]struct{}, cache *ChannelAnalysisCache) (map[llotypes.ChannelID]struct{}, error) {
	return InadmissibleChannelIDsWithin(codecs, channelDefs, admitting, cache, LegacySetLimits)
}

// InadmissibleChannelIDsWithin is InadmissibleChannelIDsWithCache within
// limits instead of LegacySetLimits.
func InadmissibleChannelIDsWithin(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions, admitting map[llotypes.ChannelID]struct{}, cache *ChannelAnalysisCache, limits SetLimits) (map[llotypes.ChannelID]struct{}, error) {
	// With nothing being admitted no channel can be implicated and no
	// admission-only finding applies, which leaves only the whole-set baseline
	// finding. This is the steady state of the v31 Observation.
	if len(admitting) == 0 {
		if res := analyzeBaseline(codecs, channelDefs, cache, limits); res.wholeSetErr != nil {
			return nil, res.wholeSetErr
		}
		return map[llotypes.ChannelID]struct{}{}, nil
	}

	res := analyzeChannelDefinitions(codecs, channelDefs, cache, limits)
	if res.wholeSetErr != nil {
		return nil, res.wholeSetErr
	}

	ids := make(map[llotypes.ChannelID]struct{})
	implicate := func(channelID llotypes.ChannelID) {
		if _, ok := admitting[channelID]; ok {
			ids[channelID] = struct{}{}
		}
	}
	for channelID := range res.channelErrs {
		implicate(channelID)
	}

	var setErr error
	for _, finding := range res.admissionFindings {
		if finding.wholeSet {
			if finding.appliesTo(admitting) {
				setErr = errors.Join(setErr, finding.err)
			}
			continue
		}
		for _, channelID := range finding.channels {
			implicate(channelID)
		}
	}

	if setErr == nil && len(ids) == 0 && len(admitting) > 0 && res.uniqueStreamIDs > res.maxStreamIDs {
		setErr = fmt.Errorf("too many unique stream IDs, got: %d/%d", res.uniqueStreamIDs, res.maxStreamIDs)
	}
	return ids, setErr
}

// verifyResult is the outcome of analyzing a definition set: baseline findings
// attributed to the channel that produced them, baseline findings that belong
// to the set as a whole, and the admission-only findings, which are filtered by
// the admitting set only when an error is materialized.
type verifyResult struct {
	channelErrs       map[llotypes.ChannelID]error
	wholeSetErr       error
	uniqueStreamIDs   int
	maxStreamIDs      int
	admissionFindings []admissionFinding
}

// setErr reports the baseline findings that implicate no particular channel.
// The unique-stream-ID budget is one of them, but it is only meaningful once
// the per-channel findings are clear (a definition that failed verification may
// have contributed stream IDs that a corrected one would not), so it is
// reported only when nothing else failed.
func (r verifyResult) setErr() error {
	if r.wholeSetErr != nil {
		return r.wholeSetErr
	}
	if len(r.channelErrs) == 0 && r.uniqueStreamIDs > r.maxStreamIDs {
		return fmt.Errorf("too many unique stream IDs, got: %d/%d", r.uniqueStreamIDs, r.maxStreamIDs)
	}
	return nil
}

// err joins every finding that applies into the single error the verification
// entry points return. Channel findings are joined in ascending channel ID
// order so that a rejected definitions file produces the same error on every
// oracle.
func (r verifyResult) err(admitting map[llotypes.ChannelID]struct{}) error {
	if r.wholeSetErr != nil {
		return r.wholeSetErr
	}

	var merr error
	channelIDs := make([]llotypes.ChannelID, 0, len(r.channelErrs))
	for channelID := range r.channelErrs {
		channelIDs = append(channelIDs, channelID)
	}
	sort.Slice(channelIDs, func(i, j int) bool { return channelIDs[i] < channelIDs[j] })
	for _, channelID := range channelIDs {
		merr = errors.Join(merr, r.channelErrs[channelID])
	}

	for _, finding := range r.admissionFindings {
		if finding.appliesTo(admitting) {
			merr = errors.Join(merr, finding.err)
		}
	}

	if merr != nil {
		return merr
	}
	if r.uniqueStreamIDs > r.maxStreamIDs {
		return fmt.Errorf("too many unique stream IDs, got: %d/%d", r.uniqueStreamIDs, r.maxStreamIDs)
	}
	return nil
}

func verifyChannelDefinitions(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions, admitting map[llotypes.ChannelID]struct{}, cache *ChannelAnalysisCache) error {
	// With nothing being admitted no admission-only finding applies, so the
	// verdict is the baseline one. This is the steady state of Observation.
	if len(admitting) == 0 {
		return analyzeBaseline(codecs, channelDefs, cache, LegacySetLimits).err(admitting)
	}
	return analyzeChannelDefinitions(codecs, channelDefs, cache, LegacySetLimits).err(admitting)
}

// analyzeBaseline applies only the baseline checks of analyzeChannelDefinitions
// and reports the same baseline findings, attributed the same way, and also
// checks the channels of a set over the cap, where analyzeChannelDefinitions
// stops because its callers then read only the cap. It derives
// nothing but the Verify verdict for each channel and builds no budget. It
// serves every entry point whose verdict cannot include an admission-only
// finding: ValidateObservation, the committed set check in Observation, and
// admission with nothing to admit.
//
// Both take their baseline checks from tooManyChannels and
// baselineChannelChecks. Keep every baseline check in those two, so the
// analyses cannot disagree on a baseline finding.
func analyzeBaseline(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions, cache *ChannelAnalysisCache, limits SetLimits) (res verifyResult) {
	res.maxStreamIDs = limits.maxStreamIDs()
	res.channelErrs = make(map[llotypes.ChannelID]error)
	// The channels are checked even when there are too many of them. A set
	// committed under a higher cap stays over a lowered one, and a vote that
	// changes one of its channels is held to the findings it adds
	// (checkChannelVote): with only the count to compare, a malformed
	// replacement would add none.
	res.wholeSetErr = tooManyChannels(channelDefs, limits.MaxChannels)

	uniqueStreamIDs := make(map[llotypes.StreamID]struct{}, len(channelDefs))
	for channelID, cd := range channelDefs {
		baselineChannelChecks(channelID, cd, channelDefs, uniqueStreamIDs,
			func() error { return verifyErrFor(cache, codecs, channelID, cd) },
			func(err error) { res.channelErrs[channelID] = errors.Join(res.channelErrs[channelID], err) },
		)
	}

	res.uniqueStreamIDs = len(uniqueStreamIDs)
	return res
}

// tooManyChannels is the baseline check on the size of the whole set.
func tooManyChannels(channelDefs llotypes.ChannelDefinitions, maxChannels int) error {
	if len(channelDefs) > maxChannels {
		return fmt.Errorf("too many channels, got: %d/%d", len(channelDefs), maxChannels)
	}
	return nil
}

// baselineChannelChecks applies the baseline checks to one channel, reporting
// every finding to base: its signing scheme, its streams, its Verify verdict,
// and a history backfill channel against the set. Every stream with an
// aggregator is added to uniqueStreamIDs.
//
// It returns false for a tombstone, which has no baseline checks, and when the
// streams fail. In either case neither verifyErr nor any further check of the
// channel applies. verifyErr is how the caller reads the Verify verdict, from
// its cache or by running Verify.
func baselineChannelChecks(
	channelID llotypes.ChannelID,
	cd llotypes.ChannelDefinition,
	channelDefs llotypes.ChannelDefinitions,
	uniqueStreamIDs map[llotypes.StreamID]struct{},
	verifyErr func() error,
	base func(error),
) bool {
	if cd.Tombstone {
		return false
	}
	// A signing scheme this build cannot sign with stops the channel from
	// reporting, wherever it came from.
	if err := VerifySigningScheme(cd); err != nil {
		base(fmt.Errorf("invalid ChannelDefinition with ID %d: %w", channelID, err))
	}
	if len(cd.Streams) == 0 {
		base(fmt.Errorf("ChannelDefinition with ID %d has no streams", channelID))
		return false
	}
	if len(cd.Streams) > MaxStreamsPerChannel {
		base(fmt.Errorf("ChannelDefinition with ID %d has too many streams, got: %d/%d", channelID, len(cd.Streams), MaxStreamsPerChannel))
		return false
	}
	for _, strm := range cd.Streams {
		if strm.Aggregator == 0 {
			base(fmt.Errorf("ChannelDefinition with ID %d has stream %d with zero aggregator (this may indicate an uninitialized struct)", channelID, strm.StreamID))
			continue
		}
		uniqueStreamIDs[strm.StreamID] = struct{}{}
	}
	if err := verifyErr(); err != nil {
		base(fmt.Errorf("invalid ChannelDefinition with ID %d: %w", channelID, err))
	}
	if cd.ReportFormat == llotypes.ReportFormatHistoryBackfill {
		if err := ValidateHistoryBackfillAgainstDefinitions(cd, channelDefs, 0); err != nil {
			base(fmt.Errorf("invalid history backfill channel %d: %w", channelID, err))
		}
	}
	return true
}

// analyzeChannelDefinitions applies every check to the set. The checks that
// need nothing but a single definition are taken from cache when it already
// holds them for that exact definition (see ChannelAnalysisCache); everything
// that involves more than one definition is computed here on every call, so
// that a finding never depends on what was analyzed before.
func analyzeChannelDefinitions(codecs map[llotypes.ReportFormat]ReportCodec, channelDefs llotypes.ChannelDefinitions, cache *ChannelAnalysisCache, limits SetLimits) (res verifyResult) {
	res.maxStreamIDs = limits.maxStreamIDs()
	res.channelErrs = make(map[llotypes.ChannelID]error)
	if res.wholeSetErr = tooManyChannels(channelDefs, limits.MaxChannels); res.wholeSetErr != nil {
		return res
	}

	// Verify in ascending channel ID order so that the errors a rejected
	// definitions file produces are the same on every oracle.
	channelIDs := make([]llotypes.ChannelID, 0, len(channelDefs))
	for channelID := range channelDefs {
		channelIDs = append(channelIDs, channelID)
	}
	sort.Slice(channelIDs, func(i, j int) bool { return channelIDs[i] < channelIDs[j] })

	// Baseline findings are attributed to the channel that produced them; a
	// cross-definition baseline finding is attributed to every channel it
	// implicates, so that skipping any one of them clears it.
	base := func(err error, channels ...llotypes.ChannelID) {
		for _, channelID := range channels {
			res.channelErrs[channelID] = errors.Join(res.channelErrs[channelID], err)
		}
	}
	// Admission-only findings are collected as they are discovered and filtered
	// against admitting once at the end. The bookkeeping the cross-definition
	// checks rely on is built for the whole set either way, so that a finding
	// does not depend on which channels are being admitted.
	admit := func(err error, channels ...llotypes.ChannelID) {
		res.admissionFindings = append(res.admissionFindings, admissionFinding{channels: channels, err: err})
	}
	admitSet := func(err error) {
		res.admissionFindings = append(res.admissionFindings, admissionFinding{wholeSet: true, err: err})
	}

	// The facts of each channel, derived once per analysis: the budget and the
	// checks below both read them, and cache may not record.
	derived := make(map[llotypes.ChannelID]channelFacts, len(channelDefs))
	factsOf := func(channelID llotypes.ChannelID, cd llotypes.ChannelDefinition) channelFacts {
		facts, ok := derived[channelID]
		if !ok {
			facts = channelFactsFor(cache, codecs, channelID, cd)
			derived[channelID] = facts
		}
		return facts
	}

	// Whole-set budgets, measured the same way the state transition
	// enforces them. Tombstones count: nothing reads their streams or opts, but
	// they are persisted in the definitions record all the same.
	budget := newChannelDefinitionsBudget(channelDefs, factsOf, limits)

	uniqueStreamIDs := make(map[llotypes.StreamID]struct{}, len(channelDefs))
	// Owners of every stream ID that will hold an aggregate: observed streams
	// come from the definitions, calculated streams from the expressions their
	// channel's opts declare. Both are collected here so that the uniqueness
	// check below can run once over the whole set.
	observedBy := make(map[llotypes.StreamID]llotypes.ChannelID, len(channelDefs))
	calculatedBy := make(map[llotypes.StreamID]llotypes.ChannelID)
	// Owners of every feed ID the definitions publish under. Two channels
	// sharing one publish conflicting reports for the same on-chain feed, so the
	// second is rejected.
	feedIDBy := make(map[[32]byte]llotypes.ChannelID)

	for _, channelID := range channelIDs {
		cd := channelDefs[channelID]

		// Opts are opaque bytes, so length is the only thing that can be
		// checked here. Admission-only: a committed definition carrying an
		// oversized blob is left alone rather than failing verification on every
		// oracle, every round.
		if len(cd.Opts) > MaxChannelOptsBytes {
			admit(fmt.Errorf("ChannelDefinition with ID %d has opts that are too long, got: %d/%d", channelID, len(cd.Opts), MaxChannelOptsBytes), channelID)
		}

		// A tombstone is persisted as is, so its streams are bounded like any
		// other. Admission-only, so that a committed tombstone stays reapable.
		if cd.Tombstone && len(cd.Streams) > MaxStreamsPerChannel {
			admit(fmt.Errorf("ChannelDefinition with ID %d has too many streams, got: %d/%d", channelID, len(cd.Streams), MaxStreamsPerChannel), channelID)
		}
		// Likewise its signing scheme: nothing signs for a tombstone, but the
		// scheme is stored and voted on with the rest of it.
		if cd.Tombstone && cd.SigningScheme != llotypes.SigningSchemeDefault && cd.SigningScheme != llotypes.SigningSchemeMerkle {
			admit(fmt.Errorf("ChannelDefinition with ID %d has unknown signing scheme %.32q", channelID, cd.SigningScheme), channelID)
		}

		if !baselineChannelChecks(channelID, cd, channelDefs, uniqueStreamIDs,
			func() error { return factsOf(channelID, cd).verifyErr },
			func(err error) { base(err, channelID) },
		) {
			continue
		}
		for _, strm := range cd.Streams {
			if strm.Aggregator == 0 {
				// Already reported by baselineChannelChecks.
				continue
			}
			// An aggregator this binary does not know has no aggregator
			// function, so the pair can never produce an aggregate. Rejected at
			// admission only: a committed definition carrying one is left alone
			// (aggregation skips the pair) rather than failing verification on
			// every oracle, every round.
			if strm.Aggregator != llotypes.AggregatorCalculated && GetAggregatorFunc(strm.Aggregator) == nil {
				admit(fmt.Errorf("ChannelDefinition with ID %d has stream %d with unknown aggregator %d", channelID, strm.StreamID, strm.Aggregator), channelID)
			}
			// Calculated streams are derived from the opts that declare them and
			// are not stored on the definition, so anything listed here is
			// observed. Definitions written by older code may still carry their
			// calculated streams inline; those are skipped so that such a
			// channel is not reported as colliding with itself.
			if strm.Aggregator != llotypes.AggregatorCalculated {
				if _, ok := observedBy[strm.StreamID]; !ok {
					observedBy[strm.StreamID] = channelID
				}
			}
		}
		facts := factsOf(channelID, cd)

		if HasCalculatedStreams(cd) {
			if facts.calculatedErr != nil {
				admit(fmt.Errorf("invalid ChannelDefinition with ID %d: %w", channelID, facts.calculatedErr), channelID)
			}
			// Keep the IDs declared before a failing entry: evaluation still
			// produces them, so they occupy their stream IDs and count against
			// the budget like any other.
			for _, streamID := range facts.calculatedIDs {
				if owner, ok := calculatedBy[streamID]; ok {
					admit(fmt.Errorf("ChannelDefinition with ID %d declares calculated stream %d already declared by channel %d", channelID, streamID, owner), channelID, owner)
					continue
				}
				calculatedBy[streamID] = channelID
			}
		}
		if facts.admissionErr != nil {
			admit(fmt.Errorf("invalid ChannelDefinition with ID %d: %w", channelID, facts.admissionErr), channelID)
		}
		switch {
		case facts.feedIDErr != nil:
			admit(fmt.Errorf("invalid ChannelDefinition with ID %d: failed to resolve feed ID: %w", channelID, facts.feedIDErr), channelID)
		case !facts.hasFeedID:
		default:
			if owner, ok := feedIDBy[facts.feedID]; ok {
				admit(fmt.Errorf("ChannelDefinition with ID %d has feed ID 0x%x already used by channel %d", channelID, facts.feedID, owner), channelID, owner)
			} else {
				feedIDBy[facts.feedID] = channelID
			}
		}
		if cd.ReportFormat == llotypes.ReportFormatHistoryBackfill {
			// The target report format decides this as much as the backfill
			// channel does, so changing either one is what installs the pair.
			if err := ValidateHistoryBackfillTarget(cd, channelDefs); err != nil {
				implicated := []llotypes.ChannelID{channelID}
				if opts, perr := ParseHistoryBackfillOpts(cd.Opts); perr == nil {
					implicated = append(implicated, opts.TargetChannelID)
				}
				admit(fmt.Errorf("invalid history backfill channel %d: %w", channelID, err), implicated...)
			}
			if err := ValidateHistoryBackfillValues(cd, channelDefs); err != nil {
				admit(fmt.Errorf("invalid history backfill channel %d: %w", channelID, err), channelID)
			}
		}
	}

	// A calculated stream that shares its ID with an observed stream would write
	// over an aggregate that is not its own. Evaluation refuses to do that, so
	// such a channel can never report, and the ID it clashes with is only
	// visible across the whole definition set -- which is why it is checked
	// here, once, rather than per channel. Only observed streams need a second
	// pass: calculated collisions are caught as they are collected above.
	for _, streamID := range sortedStreamIDs(calculatedBy) {
		if owner, ok := observedBy[streamID]; ok {
			admit(fmt.Errorf("ChannelDefinition with ID %d declares calculated stream %d, which channel %d observes", calculatedBy[streamID], streamID, owner), calculatedBy[streamID], owner)
		}
	}

	// Whole-set budgets. Each is what the sizes of the channel-definitions
	// record, the precursor and the carry-forward record, or the per-round
	// evaluation work, actually depend on; see the limits they name.
	if err := budget.Err(); err != nil {
		admitSet(err)
	}

	res.uniqueStreamIDs = len(uniqueStreamIDs)
	return res
}

// streamAggregatorPair identifies one aggregate. The aggregator is part of the
// identity because the same stream can be aggregated differently by different
// channels, and each way costs its own carried-forward value.
type streamAggregatorPair struct {
	streamID   llotypes.StreamID
	aggregator llotypes.Aggregator
}

func sortedStreamIDs(m map[llotypes.StreamID]llotypes.ChannelID) []llotypes.StreamID {
	ids := make([]llotypes.StreamID, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// SubtractChannelDefinitions returns the channels in minuend that are absent
// from subtrahend, keeping the limit lowest channel IDs.
//
// Keep the lowest IDs rather than rotating across rounds: a removal needs
// matching votes, and a fixed prefix maximizes the overlap between oracles
// whose desired sets differ slightly. Fairness is not a goal. Removed channels
// leave the committed set, so the next round reaches the following IDs, and
// only the channel definitions owner can refill the prefix.
func SubtractChannelDefinitions(minuend llotypes.ChannelDefinitions, subtrahend llotypes.ChannelDefinitions, limit int) llotypes.ChannelDefinitions {
	differenceList := []ChannelDefinitionWithID{}
	for channelID, channelDefinition := range minuend {
		if _, ok := subtrahend[channelID]; !ok {
			differenceList = append(differenceList, ChannelDefinitionWithID{channelDefinition, channelID})
		}
	}

	// Sort so we return deterministic result
	sort.Slice(differenceList, func(i, j int) bool {
		return differenceList[i].ChannelID < differenceList[j].ChannelID
	})

	if len(differenceList) > limit {
		differenceList = differenceList[:limit]
	}

	difference := llotypes.ChannelDefinitions{}
	for _, defWithID := range differenceList {
		difference[defWithID.ChannelID] = defWithID.ChannelDefinition
	}

	return difference
}
