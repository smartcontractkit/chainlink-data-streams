package calculated

import (
	"fmt"
	"slices"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// statefulSite identifies one stateful call site: the channel, the index of the
// expression in its opts, and the key the call names. A key appears at most once
// per expression, so this is unique.
type statefulSite struct {
	cid  llotypes.ChannelID
	expr int
	key  FunctionStateKey
}

// statefulCall is one call site as collected for the round.
type statefulCall struct {
	site statefulSite
	ref  *StatefulRef
	// aggregators holds the aggregator each stream argument resolves to in the
	// call's channel, zero for a nil argument.
	aggregators []llotypes.Aggregator
	// err is set when the call cannot be resolved against its channel. Such a
	// call never wins its key.
	err error
}

// statefulResult is what a call site binds: the value its key advanced to, or
// why it has none.
type statefulResult struct {
	value decimal.Decimal
	err   error
}

// statefulRound is the outcome of the round's stateful step: one result per
// call site. A nil *statefulRound means the protocol version has no replicated
// state.
type statefulRound struct {
	results map[statefulSite]statefulResult
}

// runStatefulFunctions advances every stateful function key the live channels
// reference, once, and records what each call site binds.
//
// It runs before any expression is prepared, and runs even when nothing calls a
// stateful function, so that states.Keep is called every round and the state of
// keys no channel references any more is dropped. It is sequential throughout:
// it reads replicated state through states, and its order decides which keys are
// admitted and which call wins a key.
//
// A nil states returns nil: there is nowhere for state to live, and binding
// fails every call.
func runStatefulFunctions(lggr logger.Logger, channelDefinitions llotypes.ChannelDefinitions, streamAggregates protocol.StreamAggregates, observationTimestampNanoseconds uint64, optsCache *protocol.OptsCache, states FunctionStates) *statefulRound {
	if states == nil {
		return nil
	}
	round := &statefulRound{results: map[statefulSite]statefulResult{}}

	// Collect. Calls are gathered in ascending (channel ID, expression index,
	// source order), so the first call seen for a key is its winner candidate
	// and the key's position in admission order.
	calls := collectStatefulCalls(lggr, channelDefinitions, optsCache)
	byKey := map[FunctionStateKey][]*statefulCall{}
	var order []FunctionStateKey
	for i := range calls {
		k := calls[i].site.key
		if _, ok := byKey[k]; !ok {
			order = append(order, k)
		}
		byKey[k] = append(byKey[k], &calls[i])
	}

	// Cap. order is already by lowest referencing channel ID; keys first
	// referenced by the same channel are ordered by (name, key).
	slices.SortStableFunc(order, func(a, b FunctionStateKey) int {
		ca, cb := byKey[a][0].site.cid, byKey[b][0].site.cid
		switch {
		case ca != cb:
			if ca < cb {
				return -1
			}
			return 1
		case a.less(b):
			return -1
		case b.less(a):
			return 1
		}
		return 0
	})
	admitted := order
	if len(order) > protocol.MaxStatefulKeys {
		admitted = order[:protocol.MaxStatefulKeys]
		denied := order[protocol.MaxStatefulKeys:]
		names := make([]string, len(denied))
		for i, k := range denied {
			names[i] = k.String()
			for _, call := range byKey[k] {
				round.results[call.site] = statefulResult{err: fmt.Errorf("%w: %s: %d keys are admitted before it (max %d)",
					ErrStatefulKeyDenied, k, protocol.MaxStatefulKeys, protocol.MaxStatefulKeys)}
			}
		}
		lggr.Errorw("Stateful function keys denied; channels reading them will not report",
			"denied", len(denied), "keys", names, "maxKeys", protocol.MaxStatefulKeys)
	}

	// Keep. Only admitted keys keep their state, so the stored set never
	// exceeds MaxStatefulKeys however admission shifts between rounds.
	keep := make(map[FunctionStateKey]struct{}, len(admitted))
	for _, k := range admitted {
		keep[k] = struct{}{}
	}
	states.Keep(keep)

	// Compute, in ascending key order.
	admitted = slices.Clone(admitted)
	slices.SortFunc(admitted, func(a, b FunctionStateKey) int {
		switch {
		case a.less(b):
			return -1
		case b.less(a):
			return 1
		}
		return 0
	})
	for _, k := range admitted {
		advanceStatefulKey(lggr, k, byKey[k], streamAggregates, observationTimestampNanoseconds, states, round)
	}
	return round
}

// collectStatefulCalls returns every stateful call the live expression channels
// make, in ascending (channel ID, expression index, source order).
//
// Channels prepareCalculatedStreams would skip as malformed — unresolvable opts,
// ambiguous aggregators — are skipped here too: they never evaluate, so their
// keys are not referenced. An expression that fails analysis is skipped for the
// same reason.
func collectStatefulCalls(lggr logger.Logger, channelDefinitions llotypes.ChannelDefinitions, optsCache *protocol.OptsCache) []statefulCall {
	cids := make([]llotypes.ChannelID, 0, len(channelDefinitions))
	for cid, cd := range channelDefinitions {
		if cd.Tombstone || cd.ReportFormat != llotypes.ReportFormatEVMABIEncodeUnpackedExpr {
			continue
		}
		cids = append(cids, cid)
	}
	slices.Sort(cids)

	var calls []statefulCall
	for _, cid := range cids {
		cd := channelDefinitions[cid]
		o, err := getCalculatedStreamOpts(optsCache, cd, cid)
		if err != nil {
			continue
		}
		var aggByStream map[llotypes.StreamID]llotypes.Aggregator
		for i, abi := range o.ABI {
			if abi.Expression == "" {
				continue
			}
			entry := historyAnalysisCache.entry(abi.Expression)
			if entry.err != nil || len(entry.stateful) == 0 {
				continue
			}
			if aggByStream == nil {
				if aggByStream, err = AggregatorByStream(cd); err != nil {
					break
				}
			}
			for j := range entry.stateful {
				ref := &entry.stateful[j]
				call := statefulCall{
					site:        statefulSite{cid: cid, expr: i, key: ref.StateKey()},
					ref:         ref,
					aggregators: make([]llotypes.Aggregator, len(ref.Streams)),
				}
				for a, stream := range ref.Streams {
					if stream == nil {
						continue
					}
					agg, ok := aggByStream[stream.StreamID]
					if !ok {
						call.err = fmt.Errorf("%s references stream %d, which the channel does not observe", ref.Name, stream.StreamID)
						break
					}
					call.aggregators[a] = agg
				}
				calls = append(calls, call)
			}
		}
	}
	return calls
}

// advanceStatefulKey picks the winning call for one admitted key, advances the
// key's state by one round from the winner's inputs, and records the result for
// every call site.
//
// The earliest valid call wins. A later call that disagrees with it on the
// configuration or on any stream argument fails with ErrStatefulConflict, which
// protects the established channel when a new one reuses its key. Nothing is
// written unless Eval succeeds, so every failure carries the previous state
// forward.
func advanceStatefulKey(lggr logger.Logger, k FunctionStateKey, calls []*statefulCall, streamAggregates protocol.StreamAggregates, observationTimestampNanoseconds uint64, states FunctionStates, round *statefulRound) {
	var winner *statefulCall
	var sharing []*statefulCall
	for _, call := range calls {
		switch {
		case call.err != nil:
			round.results[call.site] = statefulResult{err: fmt.Errorf("%s: %w", k, call.err)}
		case winner == nil:
			winner = call
			sharing = append(sharing, call)
		case !sameStatefulCall(winner, call):
			err := fmt.Errorf("%w: %s in channel %d differs from channel %d in its configuration or stream arguments",
				ErrStatefulConflict, k, call.site.cid, winner.site.cid)
			lggr.Errorw("Stateful function call conflicts with an earlier call using the same key; it will not report",
				"key", k.String(), "channelID", call.site.cid, "winningChannelID", winner.site.cid)
			round.results[call.site] = statefulResult{err: err}
		default:
			sharing = append(sharing, call)
		}
	}
	if winner == nil {
		return
	}
	fail := func(err error) {
		for _, call := range sharing {
			round.results[call.site] = statefulResult{err: err}
		}
	}

	inputs, err := statefulInputs(winner, streamAggregates)
	if err != nil {
		lggr.Infow("Stateful function input unavailable; state carried forward", "key", k.String(), "channelID", winner.site.cid, "error", err)
		fail(fmt.Errorf("%w: %s: %w", ErrStatefulNoInput, k, err))
		return
	}

	fn, ok := lookupStatefulFunction(k.Name)
	if !ok {
		// Unreachable: analysis only records registered functions, and the
		// registry is sealed.
		fail(fmt.Errorf("stateful function %s is not registered", k.Name))
		return
	}

	state, err := states.Get(k)
	if err != nil {
		lggr.Errorw("Failed to read stateful function state", "key", k.String(), "error", err)
		fail(fmt.Errorf("read state of %s: %w", k, err))
		return
	}
	value, next, err := evalStateful(fn, inputs, observationTimestampNanoseconds, winner.ref.Config, state)
	if err == nil && len(next) > protocol.MaxStatefulStateBytes {
		err = fmt.Errorf("returned %d bytes of state, exceeding the maximum of %d", len(next), protocol.MaxStatefulStateBytes)
	}
	if err != nil {
		lggr.Errorw("Stateful function failed; state carried forward", "key", k.String(), "channelID", winner.site.cid, "error", err)
		fail(fmt.Errorf("%s: %w", k, err))
		return
	}
	states.Put(k, slices.Clone(next))
	for _, call := range sharing {
		round.results[call.site] = statefulResult{value: value}
	}
}

// evalStateful runs fn.Eval, turning a panic into an error. A panic in a
// registered function is a bug in it, and should cost its key a round rather
// than the node.
func evalStateful(fn *StatefulFunction, inputs []*decimal.Decimal, nowNanos uint64, config, state []byte) (value decimal.Decimal, next []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			value, next, err = decimal.Decimal{}, nil, fmt.Errorf("panic in %s: %v", fn.Name, r)
		}
	}()
	return fn.Eval(inputs, nowNanos, config, state)
}

// sameStatefulCall reports whether two calls to the same key would advance it
// identically: the same configuration and the same (stream, field, aggregator)
// for every argument.
func sameStatefulCall(a, b *statefulCall) bool {
	if string(a.ref.Config) != string(b.ref.Config) || len(a.ref.Streams) != len(b.ref.Streams) {
		return false
	}
	for i, sa := range a.ref.Streams {
		sb := b.ref.Streams[i]
		if (sa == nil) != (sb == nil) {
			return false
		}
		if sa != nil && (*sa != *sb || a.aggregators[i] != b.aggregators[i]) {
			return false
		}
	}
	return true
}

// statefulInputs reads a call's stream arguments from the round's aggregates.
func statefulInputs(call *statefulCall, streamAggregates protocol.StreamAggregates) ([]*decimal.Decimal, error) {
	inputs := make([]*decimal.Decimal, len(call.ref.Streams))
	var missing []string
	for i, stream := range call.ref.Streams {
		if stream == nil {
			continue
		}
		d, ok := projectStatefulInput(streamAggregates[stream.StreamID][call.aggregators[i]], stream.Field)
		if !ok {
			missing = append(missing, stream.String())
			continue
		}
		inputs[i] = &d
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("no value for %s", strings.Join(missing, ", "))
	}
	return inputs, nil
}

// projectStatefulInput selects field from a stream value, unwrapping a
// timestamped value. A value of the wrong type for the field has no input.
func projectStatefulInput(value protocol.StreamValue, field Field) (decimal.Decimal, bool) {
	if tsv, ok := value.(*protocol.TimestampedStreamValue); ok && tsv != nil {
		value = tsv.StreamValue
	}
	switch v := value.(type) {
	case *protocol.Decimal:
		if v != nil && field == FieldValue {
			return v.Decimal(), true
		}
	case *protocol.Quote:
		if v == nil {
			return decimal.Decimal{}, false
		}
		switch field {
		case FieldBid:
			return v.Bid, true
		case FieldAsk:
			return v.Ask, true
		case FieldBenchmark:
			return v.Benchmark, true
		}
	}
	return decimal.Decimal{}, false
}

// boundScalar is a stateful call's value and the identifier its rewrite binds
// it to.
type boundScalar struct {
	name  string
	value decimal.Decimal
}

// bindStateful returns the values an expression's stateful calls bind, or the
// error of the first that has none.
func bindStateful(round *statefulRound, cid llotypes.ChannelID, expr int, refs []StatefulRef) ([]boundScalar, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if round == nil {
		// v30 has no replicated key-value state, so there is nowhere for the
		// state to live. Fail closed rather than evaluate from nothing.
		return nil, fmt.Errorf("expression calls stateful function %s, but stateful functions require replicated state, unavailable in this protocol version", refs[0].Name)
	}
	scalars := make([]boundScalar, 0, len(refs))
	for i := range refs {
		ref := &refs[i]
		result, ok := round.results[statefulSite{cid: cid, expr: expr, key: ref.StateKey()}]
		if !ok {
			return nil, fmt.Errorf("stateful function %s was not evaluated this round", ref.StateKey())
		}
		if result.err != nil {
			return nil, result.err
		}
		scalars = append(scalars, boundScalar{name: ref.envName, value: result.value})
	}
	return scalars, nil
}

// memFunctionStates is an in-memory FunctionStates, used for dry runs.
type memFunctionStates struct {
	m map[FunctionStateKey][]byte
}

func newMemFunctionStates() *memFunctionStates {
	return &memFunctionStates{m: map[FunctionStateKey][]byte{}}
}

func (s *memFunctionStates) Get(k FunctionStateKey) ([]byte, error) { return s.m[k], nil }

func (s *memFunctionStates) Put(k FunctionStateKey, state []byte) { s.m[k] = state }

func (s *memFunctionStates) Keep(keys map[FunctionStateKey]struct{}) {
	for k := range s.m {
		if _, ok := keys[k]; !ok {
			delete(s.m, k)
		}
	}
}
