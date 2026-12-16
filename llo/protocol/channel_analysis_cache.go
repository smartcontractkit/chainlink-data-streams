package protocol

import (
	"sync"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

// channelFacts is everything analyzeChannelDefinitions derives from a single
// channel definition by decoding its opts: the codec's verdicts, the feed ID the
// channel publishes under, and the calculated stream IDs its expressions
// declare.
//
// Every one of these is contractually a pure function of the definition alone
// (see ReportCodec.Verify, AdmissionVerifier and FeedIDer), which is what makes
// them cacheable. Findings that involve more than one definition are not here:
// they are recomputed from these facts on every analysis, so that a finding
// never depends on which set was analyzed first.
type channelFacts struct {
	verifyErr     error
	admissionErr  error
	feedID        [32]byte
	hasFeedID     bool
	feedIDErr     error
	calculatedIDs []llotypes.StreamID
	calculatedErr error
	twapCalls     int
}

// ChannelAnalysisCache memoizes channelFacts so that an unchanged channel
// definition has its opts decoded once rather than on every analysis.
//
// Verification runs several times per round over overlapping sets: the
// committed definitions and the desired ones in Observation, and the set each
// update-carrying observation advocates in ValidateObservation, which runs in
// its own goroutine. Decoding the opts dominates all of them, and between them
// the definitions are almost entirely the same and almost never change.
//
// Entries are keyed by channel ID and validated against the definition they
// were derived from, so a hit is an exact identity check rather than a digest
// comparison. A digest would be cheaper by a hair and would trade that
// exactness for the possibility of serving a verdict for a definition that was
// never verified, on a set whose contents are decided by vote.
//
// Definitions being changed alternate between the committed and the desired
// value within a round, so the cache holds a small number of entries per
// channel rather than one. The overlapping sets agree on everything else.
//
// Only sets derived from this node's own inputs should be recorded. Sets
// proposed by peers are verified through ReadOnly, so that a peer cannot evict
// what this node derived from the committed and the desired definitions.
//
// A nil *ChannelAnalysisCache is usable and simply memoizes nothing.
type ChannelAnalysisCache struct {
	entries  *channelAnalysisEntries
	readOnly bool
}

// channelAnalysisEntries is the state shared by a cache and its read-only
// views.
type channelAnalysisEntries struct {
	mu    sync.Mutex
	facts map[llotypes.ChannelID][]cachedChannelFacts
}

// cachedChannelFacts pairs the facts with the definition they were derived
// from. cd is the identity of the entry, not payload: a lookup is a hit only
// when the definition presented equals this one.
type cachedChannelFacts struct {
	cd    llotypes.ChannelDefinition
	facts channelFacts
}

// channelFactsRetained bounds how many definitions of one channel are
// remembered. Two is what a round asks for while a channel is being changed
// (the committed value and the desired one); the third leaves room for the
// desired value to change again before the previous one is committed.
const channelFactsRetained = 3

func NewChannelAnalysisCache() *ChannelAnalysisCache {
	return &ChannelAnalysisCache{
		entries: &channelAnalysisEntries{
			facts: make(map[llotypes.ChannelID][]cachedChannelFacts),
		},
	}
}

// ReadOnly returns a view that serves the same entries but never records new
// ones.
func (c *ChannelAnalysisCache) ReadOnly() *ChannelAnalysisCache {
	if c == nil {
		return nil
	}
	return &ChannelAnalysisCache{entries: c.entries, readOnly: true}
}

// Prune drops the entries of every channel none of sets holds. Verifying a set
// does not by itself mean the channels it omits are gone, so this is for
// callers that know which channels can still be asked about: the committed set,
// and for v31 the definitions the node wants, whose pending channels are
// analyzed again every round until they are voted in.
func (c *ChannelAnalysisCache) Prune(sets ...llotypes.ChannelDefinitions) {
	if c == nil || c.readOnly {
		return
	}
	e := c.entries
	e.mu.Lock()
	defer e.mu.Unlock()
	for channelID := range e.facts {
		kept := false
		for _, set := range sets {
			if _, ok := set[channelID]; ok {
				kept = true
				break
			}
		}
		if !kept {
			delete(e.facts, channelID)
		}
	}
}

// get returns the facts derived from exactly cd, if they are cached.
func (c *ChannelAnalysisCache) get(channelID llotypes.ChannelID, cd llotypes.ChannelDefinition) (channelFacts, bool) {
	if c == nil {
		return channelFacts{}, false
	}
	e := c.entries
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, entry := range e.facts[channelID] {
		if entry.cd.Equals(cd) {
			return entry.facts, true
		}
	}
	return channelFacts{}, false
}

// put records facts as derived from cd, evicting the channel's oldest entry
// once the bound is reached. A read-only view records nothing. cd is cloned:
// the caller's definition may share memory with a set that is mutated later,
// and the entry's identity has to stay what it was derived from.
func (c *ChannelAnalysisCache) put(channelID llotypes.ChannelID, cd llotypes.ChannelDefinition, facts channelFacts) {
	if c == nil || c.readOnly {
		return
	}
	e := c.entries
	e.mu.Lock()
	defer e.mu.Unlock()

	entries := e.facts[channelID]
	for _, entry := range entries {
		if entry.cd.Equals(cd) {
			// A concurrent analysis got there first. The facts are a pure
			// function of the definition, so the two agree.
			return
		}
	}
	entries = append(entries, cachedChannelFacts{cd: cloneChannelDefinition(cd), facts: facts})
	if len(entries) > channelFactsRetained {
		entries = entries[len(entries)-channelFactsRetained:]
	}
	e.facts[channelID] = entries
}

// channelFactsFor returns the facts for cd, decoding its opts only when they are
// not already cached.
func channelFactsFor(cache *ChannelAnalysisCache, codecs map[llotypes.ReportFormat]ReportCodec, channelID llotypes.ChannelID, cd llotypes.ChannelDefinition) channelFacts {
	if facts, ok := cache.get(channelID, cd); ok {
		return facts
	}
	facts := deriveChannelFacts(codecs, channelID, cd)
	cache.put(channelID, cd, facts)
	return facts
}

// verifyErrFor returns the Verify verdict for cd, from cache when it holds that
// exact definition. On a miss, a cache that records derives and records every
// fact, since an entry must hold everything the admission path reads. A
// read-only view or a nil cache runs Verify alone and records nothing.
func verifyErrFor(cache *ChannelAnalysisCache, codecs map[llotypes.ReportFormat]ReportCodec, channelID llotypes.ChannelID, cd llotypes.ChannelDefinition) error {
	if cache != nil && !cache.readOnly {
		return channelFactsFor(cache, codecs, channelID, cd).verifyErr
	}
	if facts, ok := cache.get(channelID, cd); ok {
		return facts.verifyErr
	}
	codec, ok := codecs[cd.ReportFormat]
	if !ok {
		return nil
	}
	return codec.Verify(cd)
}

// deriveChannelFacts decodes the channel's opts and applies every check that
// needs nothing but this definition. The errors are returned unwrapped: the
// caller wraps them with the channel ID, so that the same facts read the same
// way whichever set they are being reported against.
func deriveChannelFacts(codecs map[llotypes.ReportFormat]ReportCodec, channelID llotypes.ChannelID, cd llotypes.ChannelDefinition) (facts channelFacts) {
	if HasCalculatedStreams(cd) {
		facts.calculatedIDs, facts.calculatedErr = CalculatedStreamIDs(nil, cd, channelID)
	}

	codec, ok := codecs[cd.ReportFormat]
	if !ok {
		return facts
	}

	facts.verifyErr = codec.Verify(cd)
	if facts.verifyErr != nil {
		// Verify and FeedID are only consulted for definitions Verify accepted.
		return facts
	}
	if av, ok := codec.(AdmissionVerifier); ok {
		facts.admissionErr = av.VerifyForAdmission(cd)
	}
	if feedIDer, ok := codec.(FeedIDer); ok {
		facts.feedID, facts.hasFeedID, facts.feedIDErr = feedIDer.FeedID(cd)
	}
	if counter, ok := codec.(TWAPCounter); ok {
		facts.twapCalls = counter.TWAPCalls(cd)
	}
	return facts
}
