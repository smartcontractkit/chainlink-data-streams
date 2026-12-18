package calculated

import (
	"errors"
	"fmt"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// failingGetStates is a FunctionStates whose reads fail.
type failingGetStates struct{ *mapStates }

func (s failingGetStates) Get(FunctionStateKey) ([]byte, error) {
	return nil, errors.New("read failed")
}

func probe(stream string, key byte) string {
	return fmt.Sprintf(`%s(%s, %q, {})`, testProbe, stream, testKey(key))
}

func TestFunctionStateKey_Less(t *testing.T) {
	t.Parallel()

	a1 := FunctionStateKey{Name: "A", Key: testKeyBytes(1)}
	a2 := FunctionStateKey{Name: "A", Key: testKeyBytes(2)}
	b0 := FunctionStateKey{Name: "B", Key: testKeyBytes(0)}

	// The name orders first, whatever the key bytes.
	assert.True(t, a2.less(b0))
	assert.False(t, b0.less(a2))
	// The key bytes order within a name.
	assert.True(t, a1.less(a2))
	assert.False(t, a2.less(a1))
	// A key is not less than itself.
	assert.False(t, a1.less(a1))
}

func TestStatefulAnalysis_RejectedArguments(t *testing.T) {
	t.Parallel()

	key := testKey(1)
	for name, tc := range map[string]struct {
		expression string
		want       string
	}{
		"stream ID out of range": {fmt.Sprintf(`%s(s4294967296, nil, %q, {step: 1})`, testAccumulate, key), "out of range"},
		"computed config key":    {fmt.Sprintf(`%s(s1, nil, %q, {("st" + "ep"): 1})`, testAccumulate, key), "keys must be literal"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := ValidateExpression(tc.expression)
			require.ErrorIs(t, err, ErrHistoryExpression, tc.expression)
			require.ErrorContains(t, err, tc.want, tc.expression)
		})
	}
}

func TestRunStatefulFunctions_Collect(t *testing.T) {
	t.Parallel()

	t.Run("channels that never evaluate reference no key", func(t *testing.T) {
		t.Parallel()
		call := accumulate("nil", 1, `{step: 1}`)
		defs := statefulDefs(call, call, call)

		// Opts that do not decode.
		bad := defs[1]
		bad.Opts = []byte("not json")
		defs[1] = bad
		// A stream observed under two aggregators.
		ambiguous := defs[2]
		ambiguous.Streams = []llotypes.Stream{
			{StreamID: 1, Aggregator: llotypes.AggregatorMedian},
			{StreamID: 1, Aggregator: llotypes.AggregatorMode},
		}
		defs[2] = ambiguous
		// A different report format.
		other := defs[3]
		other.ReportFormat = llotypes.ReportFormatJSON
		defs[3] = other

		states := newMapStates()
		round := runStatefulFunctions(logger.Test(t), defs, statefulAggregates(1, 0), 1, nil, states)
		require.Len(t, states.keeps, 1)
		assert.Empty(t, states.keeps[0])
		assert.Empty(t, round.results)
		assert.Zero(t, states.gets+states.puts)
	})

	t.Run("expression-less ABI entries are skipped", func(t *testing.T) {
		t.Parallel()
		cd := llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
			Streams:      medianStreams(1, 2),
			Opts: fmt.Appendf(nil, `{"abi":[{"type":"int256"},{"type":"int256","expression":%q,"expressionStreamID":1000}]}`,
				accumulate("nil", 1, `{step: 1}`)),
		}
		states := newMapStates()
		round := runStatefulFunctions(logger.Test(t), llotypes.ChannelDefinitions{1: cd}, statefulAggregates(4, 0), 1, nil, states)
		result, ok := round.results[statefulSite{cid: 1, expr: 1, key: accumulateKey(1)}]
		require.True(t, ok, "the call is collected at its ABI index")
		require.NoError(t, result.err)
		assert.Equal(t, "4", result.value.String())
	})

	t.Run("an unresolvable call never wins its key", func(t *testing.T) {
		t.Parallel()
		// Channel 1 reads a stream it does not observe; channel 2 makes the
		// same call over streams it does. Channel 2 wins despite the higher ID.
		unobserved := fmt.Sprintf(`%s(s9, nil, %q, {step: 1})`, testAccumulate, testKey(1))
		defs := statefulDefs(unobserved, accumulate("nil", 1, `{step: 1}`))
		states := newMapStates()
		round := runStatefulFunctions(logger.Test(t), defs, statefulAggregates(3, 0), 1, nil, states)

		lost := round.results[statefulSite{cid: 1, key: accumulateKey(1)}]
		require.ErrorContains(t, lost.err, "does not observe")
		won := round.results[statefulSite{cid: 2, key: accumulateKey(1)}]
		require.NoError(t, won.err)
		assert.Equal(t, "3", won.value.String())
		assert.Equal(t, "3,1", string(states.m[accumulateKey(1)]))
	})

	t.Run("a key whose every call is unresolvable is not advanced", func(t *testing.T) {
		t.Parallel()
		defs := statefulDefs(fmt.Sprintf(`%s(s9, nil, %q, {step: 1})`, testAccumulate, testKey(1)))
		states := newMapStates()
		states.m[accumulateKey(1)] = []byte("7,1")
		round := runStatefulFunctions(logger.Test(t), defs, statefulAggregates(3, 0), 1, nil, states)
		require.ErrorContains(t, round.results[statefulSite{cid: 1, key: accumulateKey(1)}].err, "does not observe")
		// The key is still referenced, so it is kept, but nothing is read or
		// written.
		assert.Equal(t, map[FunctionStateKey]struct{}{accumulateKey(1): {}}, states.keeps[0])
		assert.Zero(t, states.gets+states.puts)
		assert.Equal(t, "7,1", string(states.m[accumulateKey(1)]))
	})

	t.Run("keys of one channel are admitted and advanced by (name, key)", func(t *testing.T) {
		t.Parallel()
		// In source order the larger key comes first, and the later name
		// before the earlier one.
		defs := statefulDefs(
			"Add("+accumulate("nil", 2, `{step: 1}`)+", "+accumulate("nil", 1, `{step: 1}`)+")",
			"Add("+probe("s1", 1)+", "+accumulate("nil", 3, `{step: 1}`)+")",
		)
		states := &orderStates{mapStates: newMapStates()}
		round := runStatefulFunctions(logger.Test(t), defs, statefulAggregates(2, 0), 1, nil, states)
		for _, result := range round.results {
			require.NoError(t, result.err)
		}
		assert.Equal(t, []FunctionStateKey{
			accumulateKey(1),
			accumulateKey(2),
			accumulateKey(3),
			{Name: testProbe, Key: testKeyBytes(1)},
		}, states.order)
	})
}

// orderStates records the order keys are read in.
type orderStates struct {
	*mapStates
	order []FunctionStateKey
}

func (s *orderStates) Get(k FunctionStateKey) ([]byte, error) {
	s.order = append(s.order, k)
	return s.mapStates.Get(k)
}

func TestRunStatefulFunctions_Advance(t *testing.T) {
	t.Parallel()

	t.Run("a failed state read fails the key and writes nothing", func(t *testing.T) {
		t.Parallel()
		call := accumulate("nil", 1, `{step: 1}`)
		defs := statefulDefs(call, call)
		states := failingGetStates{newMapStates()}
		round := runStatefulFunctions(logger.Test(t), defs, statefulAggregates(1, 0), 1, nil, states)
		for _, cid := range []llotypes.ChannelID{1, 2} {
			require.ErrorContains(t, round.results[statefulSite{cid: cid, key: accumulateKey(1)}].err, "read failed", "channel %d", cid)
		}
		assert.Zero(t, states.puts)
	})

	t.Run("a nil argument does not match a stream argument", func(t *testing.T) {
		t.Parallel()
		// TestProbe's configuration does not record which arguments are nil,
		// so only the stream comparison can tell these apart.
		defs := statefulDefs(probe("nil", 1), probe("s1", 1))
		round := runStatefulFunctions(logger.Test(t), defs, statefulAggregates(1, 0), 1, nil, newMapStates())
		key := FunctionStateKey{Name: testProbe, Key: testKeyBytes(1)}
		require.NoError(t, round.results[statefulSite{cid: 1, key: key}].err)
		require.ErrorIs(t, round.results[statefulSite{cid: 2, key: key}].err, ErrStatefulConflict)
	})
}

func TestProjectStatefulInput(t *testing.T) {
	t.Parallel()

	one, two, three := decimal.NewFromInt(1), decimal.NewFromInt(2), decimal.NewFromInt(3)
	quote := &protocol.Quote{Bid: one, Benchmark: two, Ask: three}
	for name, tc := range map[string]struct {
		value protocol.StreamValue
		field Field
		want  *decimal.Decimal
	}{
		"decimal":                {protocol.ToDecimal(one), FieldValue, &one},
		"decimal field":          {protocol.ToDecimal(one), FieldBid, nil},
		"nil decimal":            {(*protocol.Decimal)(nil), FieldValue, nil},
		"quote bid":              {quote, FieldBid, &one},
		"quote benchmark":        {quote, FieldBenchmark, &two},
		"quote ask":              {quote, FieldAsk, &three},
		"quote without a field":  {quote, FieldValue, nil},
		"nil quote":              {(*protocol.Quote)(nil), FieldBid, nil},
		"timestamped decimal":    {&protocol.TimestampedStreamValue{ObservedAtNanoseconds: 1, StreamValue: protocol.ToDecimal(two)}, FieldValue, &two},
		"timestamped quote":      {&protocol.TimestampedStreamValue{ObservedAtNanoseconds: 1, StreamValue: quote}, FieldBenchmark, &two},
		"nil timestamped":        {(*protocol.TimestampedStreamValue)(nil), FieldValue, nil},
		"timestamped nil":        {&protocol.TimestampedStreamValue{ObservedAtNanoseconds: 1}, FieldValue, nil},
		"absent":                 {nil, FieldValue, nil},
		"unsupported value type": {&protocol.TimestampedStreamValue{StreamValue: &protocol.TimestampedStreamValue{StreamValue: protocol.ToDecimal(one)}}, FieldValue, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := projectStatefulInput(tc.value, tc.field)
			if tc.want == nil {
				assert.False(t, ok)
				return
			}
			require.True(t, ok)
			assert.Equal(t, tc.want.String(), got.String())
		})
	}
}

func TestBindStateful(t *testing.T) {
	t.Parallel()

	refs, err := AnalyzeExpressionStateful(accumulate("nil", 1, `{step: 1}`))
	require.NoError(t, err)

	t.Run("no calls bind nothing", func(t *testing.T) {
		t.Parallel()
		scalars, err := bindStateful(nil, 1, 0, nil)
		require.NoError(t, err)
		assert.Nil(t, scalars)
	})

	t.Run("a call the round did not evaluate fails", func(t *testing.T) {
		t.Parallel()
		_, err := bindStateful(&statefulRound{results: map[statefulSite]statefulResult{}}, 1, 0, refs)
		require.ErrorContains(t, err, "was not evaluated this round")
	})

	t.Run("binds the call's value to its identifier", func(t *testing.T) {
		t.Parallel()
		round := &statefulRound{results: map[statefulSite]statefulResult{
			{cid: 1, expr: 0, key: accumulateKey(1)}: {value: decimal.NewFromInt(9)},
		}}
		scalars, err := bindStateful(round, 1, 0, refs)
		require.NoError(t, err)
		require.Len(t, scalars, 1)
		assert.Equal(t, "__f0", scalars[0].name)
		assert.Equal(t, "9", scalars[0].value.String())
	})
}

func TestMemFunctionStates(t *testing.T) {
	t.Parallel()

	s := newMemFunctionStates()
	s.Put(accumulateKey(1), []byte("a"))
	s.Put(accumulateKey(2), []byte("b"))

	s.Keep(map[FunctionStateKey]struct{}{accumulateKey(2): {}, accumulateKey(3): {}})
	got, err := s.Get(accumulateKey(1))
	require.NoError(t, err)
	assert.Nil(t, got, "a key not kept is dropped")
	got, err = s.Get(accumulateKey(2))
	require.NoError(t, err)
	assert.Equal(t, "b", string(got))
	assert.Len(t, s.m, 1, "keeping a key without state does not create one")

	s.Keep(nil)
	assert.Empty(t, s.m)
}
