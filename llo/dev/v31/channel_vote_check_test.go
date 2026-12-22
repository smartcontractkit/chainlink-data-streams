package llo

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// Test_Onboarding_BackfillTargets checks that onboarding finishes when history
// backfill channels sort ahead of their target. A vote that carries a
// backfill without its target fails every peer's check, so such backfills are
// held back; if they filled the vote, nothing would be left to send and the
// same vote would repeat every round.
func Test_Onboarding_BackfillTargets(t *testing.T) {
	const batch = maxObservationChannelUpdates
	t.Run("a backfill ends the first batch, its target starts the next", func(t *testing.T) {
		desired := make(llotypes.ChannelDefinitions, batch+1)
		for i := 1; i < batch; i++ {
			cd := jsonChannel()
			cd.Streams = []llotypes.Stream{{StreamID: llotypes.StreamID(1000 + i), Aggregator: llotypes.AggregatorMedian}} //nolint:gosec // G115 small constant
			desired[llotypes.ChannelID(i)] = cd                                                                            //nolint:gosec // G115 small constant
		}
		target := llotypes.ChannelID(batch + 1)
		desired[target] = handoverChannel()
		desired[llotypes.ChannelID(batch)] = backfillOf(target)
		requireOnboards(t, desired)
	})
	t.Run("backfills fill the first batch", func(t *testing.T) {
		desired := make(llotypes.ChannelDefinitions, batch+1)
		target := llotypes.ChannelID(batch + 1)
		desired[target] = handoverChannel()
		for i := 1; i <= batch; i++ {
			desired[llotypes.ChannelID(i)] = backfillOf(target) //nolint:gosec // G115 small constant
		}
		requireOnboards(t, desired)
	})
	t.Run("backfills fill the byte budget", func(t *testing.T) {
		wide := wideBackfillOf(0)
		n := maxObservationUpdateChannelDefinitionsBytes/len(wide.Opts) + 1
		desired := make(llotypes.ChannelDefinitions, n+1)
		target := llotypes.ChannelID(n + 1) //nolint:gosec // G115 small constant
		desired[target] = handoverChannel()
		for i := 1; i <= n; i++ {
			desired[llotypes.ChannelID(i)] = wideBackfillOf(target) //nolint:gosec // G115 small constant
		}
		requireOnboards(t, desired)
	})
}

// requireOnboards runs rounds in which every oracle votes from desired until
// the committed set equals it.
func requireOnboards(t *testing.T, desired llotypes.ChannelDefinitions) {
	t.Helper()
	require.Empty(t, newOnboarding(t).run(t, desired))
}

// wideBackfillOf returns a backfill with as many rows as admission allows,
// each value written out to 50 digits, so fewer than 100 fill the vote's
// bytes.
func wideBackfillOf(target llotypes.ChannelID) llotypes.ChannelDefinition {
	value := "1." + strings.Repeat("0", 48)
	rows := make([]string, protocol.MaxHistoryBackfillObservations)
	for i := range rows {
		rows[i] = fmt.Sprintf(`"%d":{"%d":"%s"}`, i+1, handoverStreamID, value)
	}
	return llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Streams:      handoverChannel().Streams,
		Opts:         []byte(fmt.Sprintf(`{"targetChannelId":%d,"observations":{%s}}`, target, strings.Join(rows, ","))),
	}
}

func backfillOf(target llotypes.ChannelID) llotypes.ChannelDefinition {
	return llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Streams:      handoverChannel().Streams,
		Opts:         []byte(fmt.Sprintf(`{"targetChannelId":%d,"observations":{"1":{"%d":"1"}}}`, target, handoverStreamID)),
	}
}

// Test_Onboarding_TargetWithBackfills checks that a target whose change breaks
// its committed backfills is voted together with their new definitions, even
// when the vote is full of other changes.
func Test_Onboarding_TargetWithBackfills(t *testing.T) {
	const batch = maxObservationChannelUpdates
	const target, backfill = llotypes.ChannelID(1), llotypes.ChannelID(2)
	committed := llotypes.ChannelDefinitions{target: channelOnStream(100), backfill: backfillOnStream(target, 100)}
	desired := llotypes.ChannelDefinitions{target: channelOnStream(999999), backfill: backfillOnStream(target, 999999)}
	for i := range batch {
		desired[llotypes.ChannelID(3+i)] = channelOnStream(llotypes.StreamID(1000 + i)) //nolint:gosec // G115 small constant
	}
	o := newOnboarding(t)
	require.Empty(t, o.run(t, committed))
	require.Empty(t, o.run(t, desired))
}

// Test_Onboarding_Converges checks that honest oracles voting from a stable,
// admissible desired set commit it, for random changes to a committed set of
// targets, their history backfills and other channels. The one exception is
// changes that must all be committed at once and don't fit in one vote: then
// the vote is empty, which voteOnChannels reports.
func Test_Onboarding_Converges(t *testing.T) {
	seeds := 40
	if testing.Short() {
		seeds = 5
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			committed, desired := randomOnboarding(rand.New(rand.NewPCG(uint64(seed), 0))) //nolint:gosec // G115 small constant
			admissible, skipped, err := admissibleChannelDefinitions(testPlugin(t).ReportCodecs, committed, desired, nil, testPlugin(t).setLimits())
			require.NoError(t, err)
			require.Empty(t, skipped)
			require.Equal(t, desired, admissible)
			o := newOnboarding(t)
			require.Empty(t, o.run(t, committed))
			stuck := o.run(t, desired)
			now := kvChannelDefs(t, o.kv)
			for id := range stuck {
				group := committedTogether(now, desired, id)
				size := 0
				for gid := range group {
					size += proto.Size(protocol.ChannelDefinitionToPackedProto(desired[gid]))
				}
				require.True(t, len(group) > maxObservationChannelUpdates || size > maxObservationUpdateChannelDefinitionsBytes,
					"channel %d is stuck but goes in with %v", id, group)
			}
		})
	}
}

// randomOnboarding returns a committed set of targets with history backfills
// and other channels, and a desired set that changes, retargets, tombstones
// and adds to them. Some desired sets carry more changes than a vote's count
// or byte limit.
func randomOnboarding(r *rand.Rand) (committed, desired llotypes.ChannelDefinitions) {
	const batch = maxObservationChannelUpdates
	committed, desired = llotypes.ChannelDefinitions{}, llotypes.ChannelDefinitions{}
	next := llotypes.ChannelID(1)
	newID := func() llotypes.ChannelID {
		// Shuffled IDs, so a backfill sorts before or after its target.
		id := next*7919%100003 + 1
		next++
		return id
	}
	nextStream := llotypes.StreamID(1)
	newStream := func() llotypes.StreamID { nextStream++; return nextStream }
	backfill := func(target llotypes.ChannelID, stream llotypes.StreamID) llotypes.ChannelDefinition {
		if r.IntN(8) == 0 {
			return wideBackfillOnStream(target, stream)
		}
		return backfillOnStream(target, stream)
	}

	type live struct {
		id     llotypes.ChannelID
		stream llotypes.StreamID
	}
	var targets []live
	for range 1 + r.IntN(8) {
		id, stream := newID(), newStream()
		committed[id] = channelOnStream(stream)
		targets = append(targets, live{id, stream})
	}
	backfillsOf := map[llotypes.ChannelID][]llotypes.ChannelID{}
	for _, tg := range targets {
		for range r.IntN(5) {
			id := newID()
			committed[id] = backfill(tg.id, tg.stream)
			backfillsOf[tg.id] = append(backfillsOf[tg.id], id)
		}
	}
	for range r.IntN(20) {
		committed[newID()] = channelOnStream(newStream())
	}
	maps.Copy(desired, committed)

	// The targets that stay live, with their desired streams.
	var kept []live
	for _, tg := range targets {
		switch r.IntN(4) {
		case 0:
			desired[tg.id] = llotypes.ChannelDefinition{Tombstone: true}
			for _, b := range backfillsOf[tg.id] {
				desired[b] = llotypes.ChannelDefinition{Tombstone: true}
			}
			continue
		case 1:
			tg.stream = newStream()
			desired[tg.id] = channelOnStream(tg.stream)
		}
		kept = append(kept, tg)
		for _, b := range backfillsOf[tg.id] {
			desired[b] = backfill(tg.id, tg.stream)
		}
	}
	for _, tg := range targets {
		for _, b := range backfillsOf[tg.id] {
			if desired[b].Tombstone || len(kept) == 0 {
				continue
			}
			switch r.IntN(6) {
			case 0:
				desired[b] = llotypes.ChannelDefinition{Tombstone: true}
			case 1:
				cd := desired[b]
				cd.Tombstone = true
				desired[b] = cd
			case 2:
				other := kept[r.IntN(len(kept))]
				desired[b] = backfill(other.id, other.stream)
			}
		}
	}
	for range r.IntN(3) {
		id, stream := newID(), newStream()
		desired[id] = channelOnStream(stream)
		for range r.IntN(4) {
			desired[newID()] = backfill(id, stream)
		}
	}
	if r.IntN(3) == 0 {
		for range batch + r.IntN(batch/2+2) {
			desired[newID()] = channelOnStream(newStream())
		}
	}
	return committed, desired
}

// onboarding is a DON whose oracles all vote from the same desired set.
type onboarding struct {
	p     *Plugin
	kv    *memKV
	cache *mockChannelDefinitionCache
	seqNr uint64
}

func newOnboarding(t *testing.T) *onboarding {
	o := &onboarding{p: testPlugin(t), kv: newMemKV(), cache: &mockChannelDefinitionCache{}, seqNr: 2}
	o.p.ChannelDefinitionCache = o.cache
	o.p.ShouldRetireCache = &mockShouldRetireCache{}
	_, err := o.p.StateTransition(tests.Context(t), 1, ocrtypes.AttributedQuery{}, emptyRound(), o.kv, testBlobs)
	require.NoError(t, err)
	return o
}

// run votes from desired until the committed set equals it, or the vote is
// empty. It returns the changes left when the vote is empty.
func (o *onboarding) run(t *testing.T, desired llotypes.ChannelDefinitions) map[llotypes.ChannelID]struct{} {
	t.Helper()
	ctx := tests.Context(t)
	o.cache.defs = desired
	limit := o.seqNr + uint64(len(protocol.ChangedChannelIDs(kvChannelDefs(t, o.kv), desired))) + 10 //nolint:gosec // G115 small constant
	for ; !equalDefs(kvChannelDefs(t, o.kv), desired); o.seqNr++ {
		require.Less(t, o.seqNr, limit, "onboarding does not converge")
		state, err := loadColdKVState(o.kv, o.p.ChannelCache)
		require.NoError(t, err)
		obs := Observation{ObservationTimestampNanoseconds: 1000 * o.seqNr}
		o.p.voteOnChannels(&obs, state)
		if len(obs.UpdateChannelDefinitions) == 0 && len(obs.RemoveChannelIDs) == 0 {
			return protocol.ChangedChannelIDs(state.channelDefinitions, desired)
		}
		encoded := mustEncodeObs(t, obs)
		require.NoError(t, o.p.ValidateObservation(ctx, o.seqNr, ocrtypes.AttributedQuery{}, ao(0, encoded), o.kv, testBlobs), "round %d", o.seqNr)
		aos := []ocrtypes.AttributedObservation{ao(0, encoded), ao(1, encoded), ao(2, encoded), ao(3, encoded)}
		_, err = o.p.StateTransition(ctx, o.seqNr, ocrtypes.AttributedQuery{}, aos, o.kv, testBlobs)
		require.NoError(t, err)
	}
	return nil
}

// committedTogether returns the changes that must be committed in the same
// round as the change of id, id included: a target and each committed backfill
// that fails against the target's new definition, and a backfill and its
// target when the backfill's new definition fails against the committed one.
func committedTogether(committed, desired llotypes.ChannelDefinitions, id llotypes.ChannelID) map[llotypes.ChannelID]struct{} {
	changed := protocol.ChangedChannelIDs(committed, desired)
	failsAgainst := func(backfill llotypes.ChannelDefinition, defs llotypes.ChannelDefinitions) (llotypes.ChannelID, bool) {
		if backfill.Tombstone || backfill.ReportFormat != llotypes.ReportFormatHistoryBackfill {
			return 0, false
		}
		opts, err := protocol.ParseHistoryBackfillOpts(backfill.Opts)
		if err != nil {
			return 0, false
		}
		if _, ok := changed[opts.TargetChannelID]; !ok {
			return 0, false
		}
		return opts.TargetChannelID, protocol.ValidateHistoryBackfillAgainstDefinitions(backfill, defs, 0) != nil
	}
	group := map[llotypes.ChannelID]struct{}{id: {}}
	for grew := true; grew; {
		grew = false
		for c := range changed {
			if target, fails := failsAgainst(committed[c], desired); fails {
				if _, in := group[target]; in {
					_, had := group[c]
					group[c] = struct{}{}
					grew = grew || !had
				}
			}
			if target, fails := failsAgainst(desired[c], committed); fails {
				if _, in := group[c]; in {
					_, had := group[target]
					group[target] = struct{}{}
					grew = grew || !had
				}
			}
		}
	}
	return group
}

func equalDefs(a, b llotypes.ChannelDefinitions) bool {
	return maps.EqualFunc(a, b, llotypes.ChannelDefinition.Equals)
}

func channelOnStream(stream llotypes.StreamID) llotypes.ChannelDefinition {
	return llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON, Streams: []llotypes.Stream{{StreamID: stream, Aggregator: llotypes.AggregatorMedian}}}
}

func backfillOnStream(target llotypes.ChannelID, stream llotypes.StreamID) llotypes.ChannelDefinition {
	return llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatHistoryBackfill,
		Streams:      channelOnStream(stream).Streams,
		Opts:         []byte(fmt.Sprintf(`{"targetChannelId":%d,"observations":{"1":{"%d":"1"}}}`, target, stream)),
	}
}

func wideBackfillOnStream(target llotypes.ChannelID, stream llotypes.StreamID) llotypes.ChannelDefinition {
	cd := wideBackfillOf(target)
	cd.Streams = channelOnStream(stream).Streams
	cd.Opts = []byte(strings.ReplaceAll(string(cd.Opts), fmt.Sprintf(`{"%d":`, handoverStreamID), fmt.Sprintf(`{"%d":`, stream)))
	return cd
}

// Test_CheckChannelVote checks that a vote is rejected only for problems it
// adds to the committed set. Each case goes through ValidateObservation's
// verdict and, where it matters, through what voteOnChannels sends.
func Test_CheckChannelVote(t *testing.T) {
	channel := func(streamID llotypes.StreamID) llotypes.ChannelDefinition {
		return llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatJSON,
			Streams:      []llotypes.Stream{{StreamID: streamID, Aggregator: llotypes.AggregatorMedian}},
		}
	}
	vote := func(t *testing.T, p *Plugin, committed, desired llotypes.ChannelDefinitions) Observation {
		t.Helper()
		p.ChannelDefinitionCache = &mockChannelDefinitionCache{defs: desired}
		var obs Observation
		p.voteOnChannels(&obs, &kvState{channelDefinitions: committed})
		return obs
	}

	t.Run("a committed channel this build rejects does not reject other updates", func(t *testing.T) {
		p := testPlugin(t)
		p.ReportCodecs = map[llotypes.ReportFormat]protocol.ReportCodec{
			llotypes.ReportFormatJSON: strictJSONCodec{rejectStream: 999},
		}
		committed := llotypes.ChannelDefinitions{1: channel(999)}
		require.NoError(t, p.channelVoteVerdict(committed, nil, llotypes.ChannelDefinitions{3: channel(300)}))
		require.ErrorContains(t, p.channelVoteVerdict(committed, nil, llotypes.ChannelDefinitions{3: channel(999)}), "this build rejects stream 999")
	})
	t.Run("a committed backfill without its target accepts the target", func(t *testing.T) {
		p := testPlugin(t)
		committed := llotypes.ChannelDefinitions{5: backfillOf(6)}
		require.NoError(t, p.channelVoteVerdict(committed, nil, llotypes.ChannelDefinitions{6: handoverChannel()}))
		require.NoError(t, p.channelVoteVerdict(committed, nil, llotypes.ChannelDefinitions{7: channel(300)}))
	})
	t.Run("an update that breaks a committed channel is rejected and not voted", func(t *testing.T) {
		p := testPlugin(t)
		committed := llotypes.ChannelDefinitions{5: backfillOf(6), 6: handoverChannel()}
		require.ErrorContains(t, p.channelVoteVerdict(committed, nil, llotypes.ChannelDefinitions{6: channel(300)}), "committed channels [5]")
		obs := vote(t, p, committed, llotypes.ChannelDefinitions{5: backfillOf(6), 6: channel(300), 7: channel(301)})
		require.Equal(t, llotypes.ChannelDefinitions{7: channel(301)}, obs.UpdateChannelDefinitions)
	})
	t.Run("a backfill whose target is not in the vote is held back alone", func(t *testing.T) {
		p := testPlugin(t)
		updates, held := verifiableChannelUpdates(p.ReportCodecs, llotypes.ChannelDefinitions{}, nil,
			llotypes.ChannelDefinitions{1: channel(300), 5: backfillOf(6)}, p.ChannelAnalysisCache, protocol.LegacySetLimits)
		require.Equal(t, llotypes.ChannelDefinitions{1: channel(300)}, updates)
		require.Equal(t, map[llotypes.ChannelID]struct{}{5: {}}, held)
		require.ErrorContains(t, p.channelVoteVerdict(llotypes.ChannelDefinitions{}, nil, llotypes.ChannelDefinitions{1: channel(300), 5: backfillOf(6)}), "target channel 6 not found")
	})
}

// A set committed under a higher channel cap stays over a lowered one. A vote
// that changes one of its channels is still checked channel by channel.
func Test_CheckChannelVote_OverChannelCap(t *testing.T) {
	ctx := tests.Context(t)
	kv := newMemKV()
	older := testPlugin(t)
	_, err := older.StateTransition(ctx, 1, ocrtypes.AttributedQuery{}, emptyRound(), kv, testBlobs)
	require.NoError(t, err)
	committed := llotypes.ChannelDefinitions{1: channelOnStream(1), 2: channelOnStream(2), 3: channelOnStream(3)}
	obs := mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 1000, UpdateChannelDefinitions: committed})
	_, err = older.StateTransition(ctx, 2, ocrtypes.AttributedQuery{}, []ocrtypes.AttributedObservation{ao(0, obs), ao(1, obs), ao(2, obs), ao(3, obs)}, kv, testBlobs)
	require.NoError(t, err)
	require.Len(t, kvChannelDefs(t, kv), 3)

	newer := testPlugin(t)
	newer.limits = &pluginLimits{set: protocol.SetLimits{MaxChannels: 2, PackedOpts: true}, votes: defaultVoteCaps}
	validate := func(updates llotypes.ChannelDefinitions) error {
		obs := mustEncodeObs(t, Observation{ObservationTimestampNanoseconds: 2000, UpdateChannelDefinitions: updates})
		return newer.ValidateObservation(ctx, 3, ocrtypes.AttributedQuery{}, ao(0, obs), kv, testBlobs)
	}
	require.ErrorContains(t, validate(llotypes.ChannelDefinitions{1: {ReportFormat: llotypes.ReportFormatJSON}}), "ChannelDefinition with ID 1 has no streams")
	require.NoError(t, validate(llotypes.ChannelDefinitions{1: channelOnStream(10)}))
}

// The source drops a tombstoned target while its backfill is still live. The
// tombstone stays, and the rest of the vote still goes in.
func Test_Onboarding_KeepsTargetOfLiveBackfill(t *testing.T) {
	const target, backfill, other = llotypes.ChannelID(1), llotypes.ChannelID(2), llotypes.ChannelID(3)
	tombstoned := handoverChannel()
	tombstoned.Tombstone = true
	o := newOnboarding(t)
	require.Empty(t, o.run(t, llotypes.ChannelDefinitions{target: handoverChannel(), backfill: backfillOf(target)}))
	require.Empty(t, o.run(t, llotypes.ChannelDefinitions{target: tombstoned, backfill: backfillOf(target)}))

	o.run(t, llotypes.ChannelDefinitions{backfill: backfillOf(target), other: channelOnStream(200)})
	require.Equal(t, llotypes.ChannelDefinitions{target: tombstoned, backfill: backfillOf(target), other: channelOnStream(200)}, kvChannelDefs(t, o.kv))
}
