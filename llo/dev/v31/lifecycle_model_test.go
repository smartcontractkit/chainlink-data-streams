package llo

import (
	"encoding/hex"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"
	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
	"github.com/smartcontractkit/chainlink-data-streams/llo/reportcodec"
)

// The lifecycle model drives the real vote, validation, state transition,
// report, retirement and promotion paths with a source that keeps changing its
// channels, at limits small enough that every budget is hit within a few
// changes. The input bytes choose each step, so a failing input replays exactly
// and `go test -fuzz FuzzChannelLifecycle` minimizes it.
//
// Every round checks:
//   - every honest observation passes every oracle's validation, and a
//     restarted oracle's;
//   - an oracle with cold caches computes the same vote, and the same
//     precursor and records from the same records;
//   - so does an oracle whose caches are off, cleared before every call, or
//     shared with every other oracle and instance (a restart picks the mode),
//     and the oracle that runs the state transition and reports rotates;
//   - a live report never claims validity from before the round its channel
//     was last a history backfill (or a tombstone of one);
//   - a backfill's watermark never moves back while it stays a backfill, and
//     never moves past a row it could have emitted.
//
// At the end, with every source in agreement and quiet, the committed set
// reaches the desired one unless no vote can carry what is left.

var lifecycleLimits = pluginLimits{
	set:   protocol.SetLimits{MaxChannels: 8, PackedOpts: true, MaxStreamIDs: 5},
	votes: voteCaps{updates: 3, bytes: 1 << 10, opts: maxObservationVoteOptsBytes},
}

const (
	lcOracles   = 4
	lcStreams   = 7 // stream IDs 1..lcStreams; more than MaxStreamIDs
	lcChannels  = 9 // channel IDs 1..lcChannels; more than MaxChannels
	lcTick      = uint64(1_000_000_000)
	lcStartTick = 30
)

type lcInput struct {
	b   []byte
	pos int
}

// next returns a choice in [0, n), or ok false once the input is spent.
func (in *lcInput) next(n int) (int, bool) {
	if in.pos >= len(in.b) {
		return 0, false
	}
	v := int(in.b[in.pos]) % n
	in.pos++
	return v, true
}

func (in *lcInput) must(n int) int {
	v, _ := in.next(n)
	return v
}

type lcInstance struct {
	name        string
	digest      ocrtypes.ConfigDigest
	predecessor *ocrtypes.ConfigDigest
	oracles     []*Plugin
	cacheModes  []lcCacheMode
	kv          *memKV
	seqNr       uint64
	retire      bool
	retiredRR   []byte
	rounds      int
	// Last round's watermarks and effective definitions, for the checks that
	// compare rounds.
	lastValidAfter map[llotypes.ChannelID]uint64
	lastDefs       []llotypes.ChannelDefinitions
}

type lcModel struct {
	t       *testing.T
	in      *lcInput
	sources []llotypes.ChannelDefinitions
	cur     *lcInstance
	staging *lcInstance
	retired *lcInstance
	ts      uint64
	ops     []string
	// lastNonLive is the last round, in any instance, at which a channel was a
	// history backfill or a tombstone of one.
	lastNonLive map[llotypes.ChannelID]uint64
	// wasBackfill says whether a channel's last untombstoned definition, in
	// any instance, was a history backfill. A tombstone emits nothing and
	// keeps the watermark of the definition it replaced.
	wasBackfill map[llotypes.ChannelID]bool
	instances   int
	// sharedAnalysis is the analysis cache of every oracle in lcCachesShared.
	// It is keyed by definition, so sharing it across instances whose channel
	// IDs and sequence numbers coincide must not change a verdict. The vote
	// verdicts and the channel cache are keyed by the channel state's sequence
	// number and so belong to one instance; they are not shared.
	sharedAnalysis *protocol.ChannelAnalysisCache
}

// lcCacheMode is how an oracle keeps its caches. Whatever the mode, it must
// compute what an oracle with fresh caches computes.
type lcCacheMode int

const (
	lcCachesOwn lcCacheMode = iota
	lcCachesOff
	lcCachesCleared
	lcCachesShared
	lcCacheModes
)

func (m *lcModel) setCacheMode(inst *lcInstance, oracle int, mode lcCacheMode) {
	p := inst.oracles[oracle]
	inst.cacheModes[oracle] = mode
	switch mode {
	case lcCachesOff:
		p.ChannelCache = nil
		p.ChannelAnalysisCache = nil
		p.voteVerdicts = nil
		p.ExpressionPins = nil
		p.BlobPayloads = nil
	case lcCachesShared:
		if m.sharedAnalysis == nil {
			m.sharedAnalysis = protocol.NewChannelAnalysisCache()
		}
		p.ChannelAnalysisCache = m.sharedAnalysis
	}
}

// clearCaches empties an lcCachesCleared oracle's caches before each call.
func (inst *lcInstance) clearCaches(oracle int) {
	if inst.cacheModes[oracle] != lcCachesCleared {
		return
	}
	p := inst.oracles[oracle]
	p.ChannelCache = protocol.NewChannelCache()
	p.ChannelAnalysisCache = protocol.NewChannelAnalysisCache()
	p.voteVerdicts = newVoteVerdicts()
	p.BlobPayloads = newBlobPayloadCache()
}

func lcLive(streams ...llotypes.StreamID) llotypes.ChannelDefinition {
	cd := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON}
	for _, s := range streams {
		cd.Streams = append(cd.Streams, llotypes.Stream{StreamID: s, Aggregator: llotypes.AggregatorMedian})
	}
	return cd
}

func lcBackfill(target llotypes.ChannelID, targetDef llotypes.ChannelDefinition, rows []int) llotypes.ChannelDefinition {
	entries := make([]string, 0, len(rows))
	for _, r := range rows {
		vals := make([]string, 0, len(targetDef.Streams))
		for _, s := range targetDef.Streams {
			vals = append(vals, fmt.Sprintf(`"%d":"%d"`, s.StreamID, r))
		}
		entries = append(entries, fmt.Sprintf(`"%d":{%s}`, r, strings.Join(vals, ",")))
	}
	return llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Streams:      slices.Clone(targetDef.Streams),
		Opts:         []byte(fmt.Sprintf(`{"targetChannelId":%d,"observations":{%s}}`, target, strings.Join(entries, ","))),
	}
}

func lcIsBackfill(cd llotypes.ChannelDefinition) bool {
	return cd.ReportFormat == llotypes.ReportFormatHistoryBackfill
}

func lcTarget(cd llotypes.ChannelDefinition) llotypes.ChannelID {
	o, err := protocol.ParseHistoryBackfillOpts(cd.Opts)
	if err != nil {
		return 0
	}
	return o.TargetChannelID
}

func lcStreamValues() protocol.StreamValues {
	sv := protocol.StreamValues{}
	for s := llotypes.StreamID(1); s <= lcStreams; s++ {
		sv[s] = protocol.ToDecimal(decimal.NewFromInt(int64(s)))
	}
	return sv
}

func (m *lcModel) newPlugin(inst *lcInstance, oracle int) *Plugin {
	p := testPlugin(m.t)
	p.Logger = logger.Nop()
	p.Config.VerboseLogging = false
	p.ConfigDigest = inst.digest
	p.PredecessorConfigDigest = inst.predecessor
	p.ShouldRetireCache = &mockShouldRetireCache{}
	p.RetirementReportCodec = protocol.CompactRetirementReportCodec{}
	p.ProtocolVersion = handoverProtocolV
	p.ChannelDefinitionCache = &lcSource{m: m, oracle: oracle}
	p.ChannelAnalysisCache = protocol.NewChannelAnalysisCache()
	p.voteVerdicts = newVoteVerdicts()
	p.limits = &lifecycleLimits
	if inst.predecessor != nil {
		var attested []byte
		if m.retired != nil && m.retired.retiredRR != nil {
			attested = attest(m.t, m.retired.retiredRR)
		}
		p.PredecessorRetirementReportCache = newPredecessorCache(m.t, attested, true)
	}
	return p
}

// lcSource is an oracle's view of the source, which the model changes between
// rounds.
type lcSource struct {
	mockChannelDefinitionCache
	m      *lcModel
	oracle int
}

func (s *lcSource) Definitions(llotypes.ChannelDefinitions) llotypes.ChannelDefinitions {
	return maps.Clone(s.m.sources[s.oracle])
}

func (m *lcModel) newInstance(predecessor *ocrtypes.ConfigDigest) *lcInstance {
	m.instances++
	inst := &lcInstance{
		name:        fmt.Sprintf("i%d", m.instances),
		digest:      ocrtypes.ConfigDigest{0x31, byte(m.instances)},
		predecessor: predecessor,
		kv:          newMemKV(),
	}
	for i := range lcOracles {
		inst.oracles = append(inst.oracles, m.newPlugin(inst, i))
	}
	inst.cacheModes = make([]lcCacheMode, lcOracles)
	return inst
}

func (m *lcModel) logf(format string, args ...any) {
	m.ops = append(m.ops, fmt.Sprintf(format, args...))
}

func (m *lcModel) failf(format string, args ...any) {
	m.t.Helper()
	m.t.Fatalf("%s\ninput: %s\nops:\n  %s", fmt.Sprintf(format, args...), hex.EncodeToString(m.in.b[:m.in.pos]), strings.Join(m.ops, "\n  "))
}

func runLifecycleModel(t *testing.T, input []byte) {
	m := &lcModel{
		t:           t,
		in:          &lcInput{b: input},
		ts:          lcStartTick * lcTick,
		lastNonLive: map[llotypes.ChannelID]uint64{},
		wasBackfill: map[llotypes.ChannelID]bool{},
	}
	for range lcOracles {
		m.sources = append(m.sources, llotypes.ChannelDefinitions{})
	}
	m.cur = m.newInstance(nil)
	m.tick()

	for {
		op, ok := m.in.next(16)
		if !ok {
			break
		}
		switch {
		case op < 6:
			m.changeSource(m.in.must(lcOracles + 3))
		case op < 8:
			// A source that publishes several changes at once leaves more
			// than one vote's worth for the DON to work through.
			for range 2 + m.in.must(4) {
				m.changeSource(lcOracles)
			}
		case op < 13:
			for range 1 + m.in.must(3) {
				m.tick()
			}
		case op == 13:
			i := m.in.must(lcOracles)
			mode := lcCacheMode(m.in.must(int(lcCacheModes)))
			m.logf("restart oracle %d, cache mode %d", i, mode)
			m.cur.oracles[i] = m.newPlugin(m.cur, i)
			m.setCacheMode(m.cur, i, mode)
		case op == 14:
			src := m.in.must(lcOracles)
			m.logf("sources agree with oracle %d", src)
			for i := range m.sources {
				m.sources[i] = maps.Clone(m.sources[src])
			}
		case op == 15:
			m.handover()
		}
	}
	m.settle()
}

// changeSource changes one oracle's source when who names one, half the
// oracles' for the next two values, and every oracle's otherwise. With half
// on each of two revisions, each revision's changes reach f+1 votes.
func (m *lcModel) changeSource(who int) {
	targets := []int{who}
	switch who {
	case 0, 1, 2, 3:
	case lcOracles + 1:
		targets = []int{0, 1}
	case lcOracles + 2:
		targets = []int{2, 3}
	default:
		targets = []int{0, 1, 2, 3}
	}
	base := m.sources[targets[0]]
	next := maps.Clone(base)
	id := llotypes.ChannelID(1 + m.in.must(lcChannels))
	cd, exists := next[id]
	stream := func() llotypes.StreamID { return llotypes.StreamID(1 + m.in.must(lcStreams)) }
	liveTargets := func() []llotypes.ChannelID {
		var out []llotypes.ChannelID
		for cid, c := range next {
			if !lcIsBackfill(c) && !c.Tombstone && c.ReportFormat != 0 && cid != id {
				out = append(out, cid)
			}
		}
		slices.Sort(out)
		return out
	}
	rows := func() []int {
		var out []int
		maxRow := int(m.ts/lcTick) - 2
		for r := 1 + m.in.must(4); r < maxRow && len(out) < 6; r += 1 + m.in.must(5) {
			out = append(out, r)
		}
		return out
	}
	var what string
	switch m.in.must(12) {
	case 10, 11:
		// Move every channel on one stream to another, as a source does when a
		// feed is replaced: a change of several channels that can fit the
		// stream budget only together.
		from, to := stream(), stream()
		if from == to {
			return
		}
		what = fmt.Sprintf("move stream %d to %d", from, to)
		for cid, c := range next {
			if c.ReportFormat == 0 {
				continue
			}
			moved := false
			ss := slices.Clone(c.Streams)
			for i := range ss {
				if ss[i].StreamID == from {
					ss[i].StreamID, moved = to, true
				}
			}
			if !moved {
				continue
			}
			if lcIsBackfill(c) {
				opts, err := protocol.ParseHistoryBackfillOpts(c.Opts)
				if err != nil {
					continue
				}
				var rs []int
				for raw := range opts.Observations {
					rs = append(rs, int(raw)) //nolint:gosec // small test rows
				}
				slices.Sort(rs)
				next[cid] = lcBackfill(opts.TargetChannelID, llotypes.ChannelDefinition{Streams: ss}, rs)
				continue
			}
			c.Streams = ss
			next[cid] = c
		}
	case 0, 1:
		what = "set live"
		ss := []llotypes.StreamID{stream()}
		if m.in.must(2) == 0 {
			ss = append(ss, stream())
		}
		slices.Sort(ss)
		ss = slices.Compact(ss)
		next[id] = lcLive(ss...)
	case 2, 3:
		ts := liveTargets()
		if len(ts) == 0 {
			return
		}
		target := ts[m.in.must(len(ts))]
		what = fmt.Sprintf("set backfill of %d", target)
		next[id] = lcBackfill(target, next[target], rows())
	case 4:
		if !exists || !lcIsBackfill(cd) {
			return
		}
		opts, err := protocol.ParseHistoryBackfillOpts(cd.Opts)
		if err != nil {
			return
		}
		target, ok := next[opts.TargetChannelID]
		if !ok || target.ReportFormat == 0 {
			return
		}
		what = "replace rows"
		next[id] = lcBackfill(opts.TargetChannelID, target, rows())
	case 5:
		if !exists {
			return
		}
		what = "tombstone"
		cd.Tombstone = true
		next[id] = cd
	case 6:
		what = "tombstone without a format"
		next[id] = llotypes.ChannelDefinition{Tombstone: true}
	case 7:
		if !exists || !cd.Tombstone {
			return
		}
		what = "restore"
		cd.Tombstone = false
		if cd.ReportFormat == 0 {
			cd = lcLive(stream())
		}
		next[id] = cd
	case 8:
		if !exists {
			return
		}
		what = "drop"
		delete(next, id)
	case 9:
		// Change a target's streams and move its backfills with it, or not.
		if !exists || lcIsBackfill(cd) || cd.ReportFormat == 0 {
			return
		}
		what = "change target streams"
		next[id] = lcLive(stream())
		if m.in.must(2) == 0 {
			what += " and its backfills"
			for bid, bcd := range next {
				if !lcIsBackfill(bcd) {
					continue
				}
				if opts, err := protocol.ParseHistoryBackfillOpts(bcd.Opts); err == nil && opts.TargetChannelID == id {
					var rs []int
					for raw := range opts.Observations {
						rs = append(rs, int(raw)) //nolint:gosec // small test rows
					}
					slices.Sort(rs)
					next[bid] = lcBackfill(id, next[id], rs)
				}
			}
		}
	}
	for _, i := range targets {
		m.sources[i] = maps.Clone(next)
	}
	m.logf("source %v: channel %d: %s", targets, id, what)
}

// tick runs one round on every running instance.
func (m *lcModel) tick() {
	m.ts += lcTick
	if m.staging != nil {
		m.round(m.staging)
	}
	m.round(m.cur)
	if m.cur.retiredRR != nil && m.retired == nil && m.staging != nil {
		m.retired = m.cur
		m.cur = m.staging
		m.staging = nil
		for i := range m.cur.oracles {
			m.cur.oracles[i].PredecessorRetirementReportCache = newPredecessorCache(m.t, attest(m.t, m.retired.retiredRR), true)
		}
		m.logf("%s retired, %s promotes next round", m.retired.name, m.cur.name)
	}
}

func (m *lcModel) handover() {
	if m.staging != nil || m.cur.lifeCycleStage() != protocol.LifeCycleStageProduction {
		return
	}
	m.retired = nil
	digest := m.cur.digest
	m.staging = m.newInstance(&digest)
	m.cur.retire = true
	m.logf("handover from %s to %s", m.cur.name, m.staging.name)
	for range 2 {
		m.tick()
	}
}

func (inst *lcInstance) lifeCycleStage() llotypes.LifeCycleStage {
	return llotypes.LifeCycleStage(inst.kv.m[string(keyLifecycle)])
}

func (m *lcModel) round(inst *lcInstance) {
	t := m.t
	t.Helper()
	ctx := tests.Context(t)
	inst.seqNr++
	seqNr := inst.seqNr
	stage := inst.lifeCycleStage()

	var aos []ocrtypes.AttributedObservation
	if seqNr == 1 {
		aos = emptyRound()
	} else {
		for i, p := range inst.oracles {
			inst.clearCaches(i)
			state, err := loadColdKVState(inst.kv, p.ChannelCache)
			require.NoError(t, err)
			obs := Observation{ObservationTimestampNanoseconds: m.ts, StreamValues: lcStreamValues(), ShouldRetire: inst.retire}
			p.voteOnChannels(&obs, state)

			cold := m.newPlugin(inst, i)
			coldState, err := loadColdKVState(inst.kv, cold.ChannelCache)
			require.NoError(t, err)
			coldObs := Observation{}
			cold.voteOnChannels(&coldObs, coldState)
			if !maps.EqualFunc(obs.UpdateChannelDefinitions, coldObs.UpdateChannelDefinitions, llotypes.ChannelDefinition.Equals) ||
				!maps.Equal(obs.RemoveChannelIDs, coldObs.RemoveChannelIDs) {
				m.failf("%s round %d: oracle %d votes differently with cold caches", inst.name, seqNr, i)
			}

			if inst.predecessor != nil && stage == protocol.LifeCycleStageStaging && m.retired != nil && m.retired.retiredRR != nil {
				attested, err := p.PredecessorRetirementReportCache.AttestedRetirementReport(*inst.predecessor)
				require.NoError(t, err)
				obs.AttestedPredecessorRetirement = attested
				obs.PredecessorSigners = handoverPredecessorSigners
				obs.PredecessorF = 1
			}
			aos = append(aos, ao(i, mustEncodeObs(t, obs)))
		}
		for _, a := range aos {
			for j, p := range append(slices.Clone(inst.oracles), m.newPlugin(inst, 0)) {
				if j < lcOracles {
					inst.clearCaches(j)
				}
				if err := p.ValidateObservation(ctx, seqNr, ocrtypes.AttributedQuery{}, a, inst.kv, testBlobs); err != nil {
					m.failf("%s round %d: oracle %d's observation fails validation on oracle %d: %v", inst.name, seqNr, a.Observer, j, err)
				}
			}
		}
	}

	defsBefore := kvChannelDefs(t, inst.kv)
	clone := newMemKV()
	for k, v := range inst.kv.m {
		clone.m[k] = slices.Clone(v)
	}
	leader := int(seqNr % lcOracles)
	inst.clearCaches(leader)
	precursor, err := inst.oracles[leader].StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, aos, inst.kv, testBlobs)
	if err != nil {
		m.failf("%s round %d: StateTransition: %v", inst.name, seqNr, err)
	}
	coldPrecursor, err := m.newPlugin(inst, 0).StateTransition(ctx, seqNr, ocrtypes.AttributedQuery{}, aos, clone, testBlobs)
	require.NoError(t, err)
	if string(precursor) != string(coldPrecursor) || !maps.EqualFunc(inst.kv.m, clone.m, func(a, b []byte) bool { return string(a) == string(b) }) {
		m.failf("%s round %d: cold caches compute a different state", inst.name, seqNr)
	}

	inst.clearCaches(leader)
	rwis, err := inst.oracles[leader].Reports(ctx, seqNr, precursor)
	require.NoError(t, err)
	var reports []emittedReport
	for _, rwi := range rwis {
		if rwi.ReportWithInfo.Info.ReportFormat == llotypes.ReportFormatRetirement {
			inst.retiredRR = rwi.ReportWithInfo.Report
			continue
		}
		if protocol.IsStagingMarker(rwi.ReportWithInfo.Info, rwi.ReportWithInfo.Report) {
			continue
		}
		r, err := reportcodec.JSONReportCodec{}.Decode(rwi.ReportWithInfo.Report)
		require.NoError(t, err)
		reports = append(reports, emittedReport{instance: inst.name, seqNr: seqNr, channelID: r.ChannelID, validAfter: r.ValidAfterNanoseconds, obsTS: r.ObservationTimestampNanoseconds, specimen: r.Specimen})
	}

	m.checkLiveProvenance(inst, seqNr, reports)
	m.checkBackfillTargets(inst, seqNr, defsBefore, kvChannelDefs(t, inst.kv))
	validAfter := kvHotState(t, inst.kv).validAfterNanoseconds
	if c, err := strconv.Atoi(os.Getenv("LIFECYCLE_MODEL_TRACE")); err == nil {
		id := llotypes.ChannelID(c) //nolint:gosec // test channel ID
		cd, ok := defsBefore[id]
		m.logf("  %s round %d (%s) at %d: channel %d defined %v backfill %v tombstone %v, watermark %d, pending %v",
			inst.name, seqNr, inst.lifeCycleStage(), m.ts, id, ok, lcIsBackfill(cd), cd.Tombstone, validAfter[id], func() bool { _, ok := kvChannelDefs(t, inst.kv)[id]; return ok }())
	}
	m.checkBackfillWatermarks(inst, seqNr, defsBefore, validAfter)
	m.noteKinds(stage, defsBefore, validAfter)

	inst.lastValidAfter = validAfter
	inst.lastDefs = append(inst.lastDefs, defsBefore)
	if len(inst.lastDefs) > 3 {
		inst.lastDefs = inst.lastDefs[1:]
	}
	inst.rounds++
}

func (m *lcModel) checkLiveProvenance(inst *lcInstance, seqNr uint64, reports []emittedReport) {
	for _, r := range reports {
		if r.specimen || r.obsTS != m.ts {
			continue
		}
		if since, ok := m.lastNonLive[r.channelID]; ok && r.validAfter < since {
			detail := ""
			if m.retired != nil && m.retired.retiredRR != nil {
				rr, err := protocol.CompactRetirementReportCodec{}.Decode(m.retired.retiredRR)
				if err == nil {
					_, wasBackfill := rr.HistoryBackfill[r.channelID]
					detail = fmt.Sprintf(" (handed over %d, backfill %v; predecessor's definition %+v; now %+v)", rr.ValidAfterNanoseconds[r.channelID], wasBackfill,
						kvChannelDefs(m.t, m.retired.kv)[r.channelID], kvChannelDefs(m.t, inst.kv)[r.channelID])
				}
			}
			m.failf("%s round %d: channel %d reports from %d, but was a history backfill at %d%s", inst.name, seqNr, r.channelID, r.validAfter, since, detail)
		}
	}
}

// checkBackfillTargets fails when a round commits a live backfill that
// admission would refuse against its target and didn't before. Every source
// holds valid pairs, so only votes from different sources combined could
// commit one. It checks with the admission rules, not the state
// transition's helper, so a gap in that helper shows here.
func (m *lcModel) checkBackfillTargets(inst *lcInstance, seqNr uint64, before, after llotypes.ChannelDefinitions) {
	valid := func(cd llotypes.ChannelDefinition, defs llotypes.ChannelDefinitions) bool {
		return protocol.ValidateHistoryBackfillAgainstDefinitions(cd, defs, 0) == nil &&
			protocol.ValidateHistoryBackfillTarget(cd, defs) == nil
	}
	for id, cd := range after {
		if cd.Tombstone || !lcIsBackfill(cd) || valid(cd, after) {
			continue
		}
		if prev, ok := before[id]; ok && prev.Equals(cd) && !valid(cd, before) {
			continue
		}
		opts, _ := protocol.ParseHistoryBackfillOpts(cd.Opts)
		m.failf("%s round %d: commits backfill %d, which doesn't match target %d", inst.name, seqNr, id, opts.TargetChannelID)
	}
}

// noteKinds records, after the checks, which channels were backfills this
// round. Only the production instance counts: a staging one reports nothing
// and promotion replaces its watermarks, and a retired one is done. A channel
// whose watermark the production instance dropped starts afresh if it comes
// back, so what it was before no longer matters.
func (m *lcModel) noteKinds(stage llotypes.LifeCycleStage, defs llotypes.ChannelDefinitions, validAfter map[llotypes.ChannelID]uint64) {
	if stage != protocol.LifeCycleStageProduction {
		return
	}
	for id := range m.wasBackfill {
		if _, ok := validAfter[id]; !ok {
			delete(m.wasBackfill, id)
			delete(m.lastNonLive, id)
		}
	}
	for id, cd := range defs {
		if cd.ReportFormat != 0 && !cd.Tombstone {
			m.wasBackfill[id] = lcIsBackfill(cd)
		}
		if m.wasBackfill[id] && (lcIsBackfill(cd) || cd.Tombstone) {
			m.lastNonLive[id] = m.ts
		}
	}
}

func (m *lcModel) checkBackfillWatermarks(inst *lcInstance, seqNr uint64, defs llotypes.ChannelDefinitions, validAfter map[llotypes.ChannelID]uint64) {
	if inst.lastValidAfter == nil || len(inst.lastDefs) == 0 {
		return
	}
	prevDefs := inst.lastDefs[len(inst.lastDefs)-1]
	for id, cd := range defs {
		prevCD, wasThere := prevDefs[id]
		if !wasThere || !lcIsBackfill(cd) || !lcIsBackfill(prevCD) || lcTarget(cd) != lcTarget(prevCD) {
			// A backfill of another target starts again from its first row.
			continue
		}
		before, had := inst.lastValidAfter[id]
		after, has := validAfter[id]
		if !had || !has {
			continue
		}
		if after < before {
			// A tombstone keeps whatever watermark the channel had, which
			// may be a live one: a backfill brought back from it then starts
			// from its first row. Rows may repeat; none is skipped.
			if after == 0 && prevCD.Tombstone {
				continue
			}
			m.failf("%s round %d: backfill %d's watermark moves back from %d to %d", inst.name, seqNr, id, before, after)
		}
		if after == before {
			continue
		}
		// Rows every recent definition holds between the two watermarks
		// were emittable and must not be skipped.
		for _, raw := range lcStableRows(id, append(slices.Clone(inst.lastDefs), defs)) {
			ns := raw * lcTick
			if ns > before && ns < after {
				m.failf("%s round %d: backfill %d's watermark moves from %d to %d past row %d", inst.name, seqNr, id, before, after, ns)
			}
		}
	}
}

// lcStableRows returns the rows of channel id that every one of defs holds
// with the same target, when id is a backfill in each.
func lcStableRows(id llotypes.ChannelID, defs []llotypes.ChannelDefinitions) []uint64 {
	var rows map[uint64]struct{}
	var target llotypes.ChannelID
	for i, d := range defs {
		cd, ok := d[id]
		if !ok || !lcIsBackfill(cd) {
			return nil
		}
		opts, err := protocol.ParseHistoryBackfillOpts(cd.Opts)
		if err != nil {
			return nil
		}
		tcd, ok := d[opts.TargetChannelID]
		if !ok || tcd.Tombstone || tcd.ReportFormat == 0 {
			return nil
		}
		if i == 0 {
			target = opts.TargetChannelID
			rows = map[uint64]struct{}{}
			for raw := range opts.Observations {
				rows[raw] = struct{}{}
			}
			continue
		}
		if opts.TargetChannelID != target {
			return nil
		}
		for raw := range rows {
			if _, ok := opts.Observations[raw]; !ok {
				delete(rows, raw)
			}
		}
	}
	return slices.Sorted(maps.Keys(rows))
}

// settle brings every source into agreement, lets the DON vote until nothing
// changes, and checks that it got as far as a vote can take it.
func (m *lcModel) settle() {
	for i := range m.sources {
		m.sources[i] = maps.Clone(m.sources[0])
	}
	m.logf("settle")
	if m.staging != nil {
		for range 6 {
			m.tick()
		}
	}
	for range 4 * lcChannels {
		m.tick()
	}
	inst := m.cur
	p := inst.oracles[0]
	committed := kvChannelDefs(m.t, inst.kv)
	admissible, _, err := admissibleChannelDefinitions(p.ReportCodecs, committed, canonicalOpts(committed, m.sources[0]), nil, p.setLimits())
	if err != nil {
		return
	}
	pending := map[llotypes.ChannelID]llotypes.ChannelDefinition{}
	for id, cd := range admissible {
		if c, ok := committed[id]; !ok || !c.Equals(cd) {
			pending[id] = cd
		}
	}
	// A tombstone stays while a live backfill still targets it: removing it
	// would leave the backfill matching nothing, so the source has to move or
	// tombstone the backfill first.
	targeted := map[llotypes.ChannelID]bool{}
	for _, cd := range committed {
		if lcIsBackfill(cd) && !cd.Tombstone {
			targeted[lcTarget(cd)] = true
		}
	}
	for id, cd := range committed {
		if _, desired := admissible[id]; !desired && cd.Tombstone && !targeted[id] {
			m.failf("tombstone %d is not removed", id)
		}
	}
	if len(pending) == 0 {
		return
	}
	// What is left must be something no vote can carry: each change fails on
	// its own, and together too, or there are too many to vote together.
	for id, cd := range pending {
		if failing, err := checkChannelVote(p.ReportCodecs, committed, nil, llotypes.ChannelDefinitions{id: cd}, nil, p.setLimits()); err == nil && len(failing) == 0 {
			selected := channelUpdateVotes(committed, admissible, lifecycleLimits.votes)
			failing, verr := checkChannelVote(p.ReportCodecs, committed, nil, selected, nil, p.setLimits())
			kept, held := verifiableChannelUpdates(p.ReportCodecs, committed, nil, selected, nil, p.setLimits())
			m.failf("channel %d's change passes on its own but is never committed; pending %v; the vote selects %v, which fails %v (%v); it keeps %v and holds %v",
				id, slices.Sorted(maps.Keys(pending)), slices.Sorted(maps.Keys(selected)), slices.Sorted(maps.Keys(failing)), verr,
				slices.Sorted(maps.Keys(kept)), slices.Sorted(maps.Keys(held)))
		}
	}
	if len(pending) <= lifecycleLimits.votes.updates {
		if failing, err := checkChannelVote(p.ReportCodecs, committed, nil, pending, nil, p.setLimits()); err == nil && len(failing) == 0 {
			m.failf("pending changes %v pass together but are never committed", slices.Sorted(maps.Keys(pending)))
		}
	}
}

func lcSeedInputs(n int) [][]byte {
	rng := rand.New(rand.NewPCG(31, 1)) //nolint:gosec // reproducible test inputs
	out := make([][]byte, n)
	for i := range out {
		b := make([]byte, 80+rng.IntN(240))
		for j := range b {
			b[j] = byte(rng.IntN(256))
		}
		out[i] = b
	}
	return out
}

func TestChannelLifecycleModel(t *testing.T) {
	n := 200
	if testing.Short() {
		n = 20
	}
	if s, err := strconv.Atoi(os.Getenv("LIFECYCLE_MODEL_RUNS")); err == nil {
		n = s
	}
	for i, input := range lcSeedInputs(n) {
		t.Run(strconv.Itoa(i), func(t *testing.T) { runLifecycleModel(t, input) })
	}
}

// TestChannelLifecycleModelReplay replays the input that a failure printed,
// given in hex in LIFECYCLE_MODEL_INPUT. LIFECYCLE_MODEL_TRACE set to a
// channel ID logs that channel's definition and watermark every round.
func TestChannelLifecycleModelReplay(t *testing.T) {
	raw := os.Getenv("LIFECYCLE_MODEL_INPUT")
	if raw == "" {
		t.Skip("LIFECYCLE_MODEL_INPUT is not set")
	}
	input, err := hex.DecodeString(raw)
	require.NoError(t, err)
	runLifecycleModel(t, input)
}

func FuzzChannelLifecycle(f *testing.F) {
	for _, input := range lcSeedInputs(20) {
		f.Add(input)
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		if len(input) > 600 {
			return
		}
		runLifecycleModel(t, input)
	})
}

var _ ocr3_1types.KeyValueStateReadWriter = (*memKV)(nil)
