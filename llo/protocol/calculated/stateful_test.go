package calculated

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// The tests register two toy stateful functions.
//
// TestAccumulate(a, b | nil, key, {step: "<decimal>"}) keeps a running sum of
// step*(a+b) and a count of the rounds it advanced, and returns the sum. Its
// optional flags make Eval misbehave on purpose: fail returns an error, oversize
// returns more state than allowed, and panic panics.
//
// TestProbe(a | nil, key, {...}) accepts any configuration and records the Go
// types ParseConfig was handed, so the literal types of the contract are pinned.
const (
	testAccumulate = "TestAccumulate"
	testProbe      = "TestProbe"
)

func init() {
	RegisterStatefulFunction(StatefulFunction{
		Name:        testAccumulate,
		StreamArgs:  2,
		NilableArgs: []bool{false, true},
		ParseConfig: parseAccumulateConfig,
		Eval:        evalAccumulate,
	})
	RegisterStatefulFunction(StatefulFunction{
		Name:        testProbe,
		StreamArgs:  1,
		NilableArgs: []bool{true},
		ParseConfig: parseProbeConfig,
		Eval: func(inputs []*decimal.Decimal, _ uint64, _, _ []byte) (decimal.Decimal, []byte, error) {
			if inputs[0] == nil {
				return decimal.Zero, nil, nil
			}
			return *inputs[0], nil, nil
		},
	})
}

func parseAccumulateConfig(fields map[string]any, nilArgs []bool) ([]byte, error) {
	var step decimal.Decimal
	switch v := fields["step"].(type) {
	case nil:
		return nil, errors.New("step is required")
	case int:
		step = decimal.NewFromInt(int64(v))
	case string:
		d, err := decimal.NewFromString(v)
		if err != nil {
			return nil, fmt.Errorf("step: %w", err)
		}
		step = d
	case float64:
		return nil, errors.New("step: quote decimal values")
	default:
		return nil, fmt.Errorf("step: unsupported type %T", v)
	}
	flags := ""
	for _, name := range []string{"fail", "oversize", "panic"} {
		switch v := fields[name].(type) {
		case nil:
		case bool:
			if v {
				flags += ";" + name
			}
		default:
			return nil, fmt.Errorf("%s: must be a bool", name)
		}
	}
	for name := range fields {
		switch name {
		case "step", "fail", "oversize", "panic":
		default:
			return nil, fmt.Errorf("unknown key %s", name)
		}
	}
	return fmt.Appendf(nil, "step=%s;nilB=%t%s", step.String(), nilArgs[1], flags), nil
}

func evalAccumulate(inputs []*decimal.Decimal, _ uint64, config, state []byte) (decimal.Decimal, []byte, error) {
	cfg := string(config)
	if strings.Contains(cfg, ";fail") {
		return decimal.Decimal{}, nil, errors.New("configured to fail")
	}
	if strings.Contains(cfg, ";panic") {
		panic("configured to panic")
	}
	step := decimal.RequireFromString(strings.TrimPrefix(strings.Split(cfg, ";")[0], "step="))

	sum, count := decimal.Zero, int64(0)
	if state != nil {
		parts := strings.Split(string(state), ",")
		if len(parts) != 2 {
			return decimal.Decimal{}, nil, fmt.Errorf("undecodable state %q", state)
		}
		sum = decimal.RequireFromString(parts[0])
		if _, err := fmt.Sscan(parts[1], &count); err != nil {
			return decimal.Decimal{}, nil, err
		}
	}
	add := *inputs[0]
	if inputs[1] != nil {
		add = add.Add(*inputs[1])
	}
	sum = sum.Add(step.Mul(add))
	count++
	next := fmt.Appendf(nil, "%s,%d", sum.String(), count)
	if strings.Contains(cfg, ";oversize") {
		next = make([]byte, protocol.MaxStatefulStateBytes+1)
	}
	return sum, next, nil
}

var probeSeen sync.Map // config key -> Go type name

func parseProbeConfig(fields map[string]any, nilArgs []bool) ([]byte, error) {
	for name, value := range fields {
		probeSeen.Store(name, fmt.Sprintf("%T", value))
	}
	probeSeen.Store("nilArgs", fmt.Sprint(nilArgs))
	return []byte("probe"), nil
}

// testKey returns a key literal whose 32 bytes are all b.
func testKey(b byte) string {
	return "0x" + strings.Repeat(hex.EncodeToString([]byte{b}), 32)
}

func testKeyBytes(b byte) [32]byte {
	var k [32]byte
	for i := range k {
		k[i] = b
	}
	return k
}

// accumulate returns a TestAccumulate call over s1 and s2 (or nil).
func accumulate(b string, key byte, config string) string {
	return fmt.Sprintf("%s(s1, %s, %q, %s)", testAccumulate, b, testKey(key), config)
}

// mapStates is a FunctionStates that applies Put immediately and records what
// it was asked.
type mapStates struct {
	m     map[FunctionStateKey][]byte
	keeps []map[FunctionStateKey]struct{}
	puts  int
	gets  int
}

func newMapStates() *mapStates { return &mapStates{m: map[FunctionStateKey][]byte{}} }

func (s *mapStates) Get(k FunctionStateKey) ([]byte, error) { s.gets++; return s.m[k], nil }

func (s *mapStates) Put(k FunctionStateKey, state []byte) { s.puts++; s.m[k] = state }

func (s *mapStates) Keep(keys map[FunctionStateKey]struct{}) {
	s.keeps = append(s.keeps, keys)
	for k := range s.m {
		if _, ok := keys[k]; !ok {
			delete(s.m, k)
		}
	}
}

func accumulateKey(b byte) FunctionStateKey {
	return FunctionStateKey{Name: testAccumulate, Key: testKeyBytes(b)}
}

// statefulDefs builds expression channels over median streams 1 and 2, channel
// i+1 evaluating expressions[i] into stream 1000+i.
func statefulDefs(expressions ...string) llotypes.ChannelDefinitions {
	defs := llotypes.ChannelDefinitions{}
	for i, expression := range expressions {
		defs[llotypes.ChannelID(i+1)] = llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
			Streams:      medianStreams(1, 2),
			Opts: fmt.Appendf(nil, `{"abi":[{"type":"int256","expression":%q,"expressionStreamID":%d}]}`,
				expression, 1000+i),
		}
	}
	return defs
}

func statefulAggregates(s1, s2 int64) protocol.StreamAggregates {
	return protocol.StreamAggregates{
		1: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(s1))},
		2: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(s2))},
	}
}

// calculatedValue returns the calculated value of a stream, or "" if none was
// written.
func calculatedValue(t *testing.T, aggregates protocol.StreamAggregates, sid llotypes.StreamID) string {
	t.Helper()
	v, ok := aggregates[sid][llotypes.AggregatorCalculated]
	if !ok {
		return ""
	}
	d, ok := v.(*protocol.Decimal)
	require.True(t, ok)
	return d.Decimal().String()
}

func processWithState(t *testing.T, defs llotypes.ChannelDefinitions, aggregates protocol.StreamAggregates, ts uint64, states FunctionStates) {
	t.Helper()
	ProcessCalculatedStreamsWithState(logger.Test(t), defs, aggregates, ts, protocol.NewOptsCache(), nil, states)
}

func TestStatefulRegistry_Validation(t *testing.T) {
	t.Parallel()

	valid := func() StatefulFunction {
		return StatefulFunction{
			Name:        "Valid",
			StreamArgs:  1,
			NilableArgs: []bool{false},
			ParseConfig: parseProbeConfig,
			Eval: func([]*decimal.Decimal, uint64, []byte, []byte) (decimal.Decimal, []byte, error) {
				return decimal.Zero, nil, nil
			},
		}
	}
	for name, mutate := range map[string]func(*StatefulFunction){
		"empty name":           func(fn *StatefulFunction) { fn.Name = "" },
		"lower case name":      func(fn *StatefulFunction) { fn.Name = "valid" },
		"name with underscore": func(fn *StatefulFunction) { fn.Name = "Va_lid" },
		"name too long":        func(fn *StatefulFunction) { fn.Name = "V" + strings.Repeat("a", protocol.MaxStatefulFunctionNameBytes) },
		"built-in name":        func(fn *StatefulFunction) { fn.Name = "Add" },
		"Duration":             func(fn *StatefulFunction) { fn.Name = "Duration" },
		"History":              func(fn *StatefulFunction) { fn.Name = HistoryFunctionName },
		"TWAP":                 func(fn *StatefulFunction) { fn.Name = "TWAP" },
		"no stream args":       func(fn *StatefulFunction) { fn.StreamArgs, fn.NilableArgs = 0, nil },
		"too many stream args": func(fn *StatefulFunction) { fn.StreamArgs, fn.NilableArgs = 5, make([]bool, 5) },
		"nilable mismatch":     func(fn *StatefulFunction) { fn.NilableArgs = []bool{true, true} },
		"no ParseConfig":       func(fn *StatefulFunction) { fn.ParseConfig = nil },
		"no Eval":              func(fn *StatefulFunction) { fn.Eval = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fn := valid()
			mutate(&fn)
			require.Error(t, newStatefulRegistry().register(fn))
		})
	}

	t.Run("valid, then duplicate", func(t *testing.T) {
		t.Parallel()
		r := newStatefulRegistry()
		require.NoError(t, r.register(valid()))
		require.ErrorContains(t, r.register(valid()), "already registered")
	})

	t.Run("sealed by the first lookup", func(t *testing.T) {
		t.Parallel()
		r := newStatefulRegistry()
		_, ok := r.lookup("Valid")
		require.False(t, ok)
		require.ErrorContains(t, r.register(valid()), "registered after")
	})

	t.Run("NilableArgs is copied", func(t *testing.T) {
		t.Parallel()
		r := newStatefulRegistry()
		fn := valid()
		require.NoError(t, r.register(fn))
		fn.NilableArgs[0] = true
		got, ok := r.lookup("Valid")
		require.True(t, ok)
		require.False(t, got.NilableArgs[0])
	})
}

func TestRegisterStatefulFunction_PanicsAfterSealing(t *testing.T) {
	t.Parallel()

	// Any analysis seals the process-wide registry.
	require.NoError(t, ValidateExpression("Add(s1, s2)"))
	require.Panics(t, func() {
		RegisterStatefulFunction(StatefulFunction{
			Name:        "TooLate",
			StreamArgs:  1,
			NilableArgs: []bool{false},
			ParseConfig: parseProbeConfig,
			Eval:        evalAccumulate,
		})
	})
	_, ok := lookupStatefulFunction("TooLate")
	require.False(t, ok)
}

func TestStatefulAnalysis(t *testing.T) {
	t.Parallel()

	t.Run("recovers the call", func(t *testing.T) {
		t.Parallel()
		expression := fmt.Sprintf(`Add(%s(s1_bid, nil, %q, {step: 2}), 1)`, testAccumulate, testKey(0xab))
		refs, err := AnalyzeExpressionStateful(expression)
		require.NoError(t, err)
		require.Len(t, refs, 1)
		assert.Equal(t, testAccumulate, refs[0].Name)
		assert.Equal(t, testKeyBytes(0xab), refs[0].Key)
		require.Len(t, refs[0].Streams, 2)
		assert.Equal(t, &StatefulStreamRef{StreamID: 1, Field: FieldBid}, refs[0].Streams[0])
		assert.Nil(t, refs[0].Streams[1])
		assert.Equal(t, "step=2;nilB=true", string(refs[0].Config))
		assert.Equal(t, "__f0", refs[0].envName)
		assert.Equal(t, accumulateKey(0xab), refs[0].StateKey())

		// The function name is not a free name: it is never bound.
		_, _, names, err := analyzeHistoryExpression(expression)
		require.NoError(t, err)
		assert.Equal(t, []string{"Add", "s1_bid"}, names)
	})

	t.Run("key case is not significant", func(t *testing.T) {
		t.Parallel()
		refs, err := AnalyzeExpressionStateful(fmt.Sprintf(`%s(s1, nil, %q, {step: 1})`, testAccumulate, strings.ToUpper(testKey(0xab))[0:1]+"x"+strings.ToUpper(testKey(0xab))[2:]))
		require.NoError(t, err)
		require.Len(t, refs, 1)
		assert.Equal(t, testKeyBytes(0xab), refs[0].Key)
	})

	t.Run("two calls are numbered in source order", func(t *testing.T) {
		t.Parallel()
		refs, err := AnalyzeExpressionStateful("Div(" + accumulate("nil", 1, `{step: 1}`) + ", " + accumulate("s2", 2, `{step: 1}`) + ")")
		require.NoError(t, err)
		require.Len(t, refs, 2)
		assert.Equal(t, "__f0", refs[0].envName)
		assert.Equal(t, testKeyBytes(1), refs[0].Key)
		assert.Equal(t, "__f1", refs[1].envName)
		assert.Equal(t, testKeyBytes(2), refs[1].Key)
	})

	t.Run("an expression without stateful calls has none", func(t *testing.T) {
		t.Parallel()
		refs, err := AnalyzeExpressionStateful("Add(s1, s2)")
		require.NoError(t, err)
		assert.Empty(t, refs)
	})

	t.Run("accepted positions", func(t *testing.T) {
		t.Parallel()
		call := accumulate("nil", 1, `{step: 1}`)
		for _, expression := range []string{
			call,
			"Sub(" + call + ", s1)",
			"Max(" + call + ", s2)",
			"Avg(" + call + ", s1, s2)",
			"SMA(History(s1, 3), Round(" + call + ", 0))",
			"Add(" + call + ", Avg(History(s2, 2)))",
			"let x = " + call + "; Mul(x, 2)",
		} {
			require.NoError(t, ValidateExpression(expression), expression)
		}
	})

	t.Run("literal config types", func(t *testing.T) {
		t.Parallel()
		_, err := AnalyzeExpressionStateful(fmt.Sprintf(`%s(nil, %q, {i: 1, n: -2, f: 1.5, g: -2.5, s: "x", b: true, d: Duration("5s")})`, testProbe, testKey(0x77)))
		require.NoError(t, err)
		for name, want := range map[string]string{
			"i": "int", "n": "int", "f": "float64", "g": "float64", "s": "string", "b": "bool",
			"d": fmt.Sprintf("%T", time.Duration(0)), "nilArgs": "[true]",
		} {
			got, ok := probeSeen.Load(name)
			require.True(t, ok, name)
			assert.Equal(t, want, got, name)
		}
	})
}

func TestStatefulAnalysis_Rejected(t *testing.T) {
	t.Parallel()

	key := testKey(1)
	for name, tc := range map[string]struct {
		expression string
		want       string
	}{
		"too few arguments":     {fmt.Sprintf(`%s(s1, %q, {step: 1})`, testAccumulate, key), "takes exactly 4 arguments"},
		"too many arguments":    {fmt.Sprintf(`%s(s1, s2, s1, %q, {step: 1})`, testAccumulate, key), "takes exactly 4 arguments"},
		"computed stream":       {fmt.Sprintf(`%s(Add(s1, 1), nil, %q, {step: 1})`, testAccumulate, key), "must be a stream identifier"},
		"not a stream":          {fmt.Sprintf(`%s(x1, nil, %q, {step: 1})`, testAccumulate, key), "is not a stream identifier"},
		"timestamp":             {fmt.Sprintf(`%s(s1_timestamp, nil, %q, {step: 1})`, testAccumulate, key), "_timestamp"},
		"nil where not nilable": {fmt.Sprintf(`%s(nil, s2, %q, {step: 1})`, testAccumulate, key), "may not be nil"},
		"history argument":      {fmt.Sprintf(`%s(History(s1, 2), nil, %q, {step: 1})`, testAccumulate, key), "is not a stream identifier"},
		"nested call":           {fmt.Sprintf(`%s(%s, nil, %q, {step: 1})`, testAccumulate, accumulate("nil", 2, `{step: 1}`), key), "is not a stream identifier"},
		"computed key":          {fmt.Sprintf(`%s(s1, nil, s2, {step: 1})`, testAccumulate), "key must be a string literal"},
		"short key":             {fmt.Sprintf(`%s(s1, nil, "0x1234", {step: 1})`, testAccumulate), "64 hex digits"},
		"key without 0x":        {fmt.Sprintf(`%s(s1, nil, %q, {step: 1})`, testAccumulate, "00"+key[2:]), "64 hex digits"},
		"key not hex":           {fmt.Sprintf(`%s(s1, nil, %q, {step: 1})`, testAccumulate, "0x"+strings.Repeat("zz", 32)), "not hex"},
		"config not a map":      {fmt.Sprintf(`%s(s1, nil, %q, 1)`, testAccumulate, key), "configuration must be a map literal"},
		"computed config value": {fmt.Sprintf(`%s(s1, nil, %q, {step: s2})`, testAccumulate, key), "must be a literal"},
		"duplicate config key":  {fmt.Sprintf(`%s(s1, nil, %q, {step: 1, step: 2})`, testAccumulate, key), "more than once"},
		"bad duration":          {fmt.Sprintf(`%s(nil, %q, {d: Duration("x")})`, testProbe, key), "time: invalid duration"},
		"config refused":        {fmt.Sprintf(`%s(s1, nil, %q, {step: 1.5})`, testAccumulate, key), "quote decimal values"},
		"config missing key":    {fmt.Sprintf(`%s(s1, nil, %q, {})`, testAccumulate, key), "step is required"},
		"same key twice":        {"Add(" + accumulate("nil", 1, `{step: 1}`) + ", " + accumulate("s2", 1, `{step: 2}`) + ")", "used more than once"},
		"too many calls": {
			"Add(Add(" + accumulate("nil", 1, `{step: 1}`) + ", " + accumulate("nil", 2, `{step: 1}`) + "), " + accumulate("nil", 3, `{step: 1}`) + ")",
			"more than 2 stateful function calls",
		},
		"reserved identifier":  {"Add(__f0, 1)", "reserved stateful function namespace"},
		"reserved suffix":      {"Add(x__f12, 1)", "reserved stateful function namespace"},
		"bare function name":   {"Add(" + testAccumulate + ", 1)", "can only be called directly"},
		"window function":      {"Count(" + accumulate("nil", 1, `{step: 1}`) + ")", "takes a history window"},
		"window function TWAP": {"TWAP(" + accumulate("nil", 1, `{step: 1}`) + `, {window: Duration("3s")})`, "takes a history window"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := ValidateExpression(tc.expression)
			require.ErrorIs(t, err, ErrHistoryExpression, tc.expression)
			require.ErrorContains(t, err, tc.want, tc.expression)
			refs, err := AnalyzeExpressionStateful(tc.expression)
			require.Error(t, err)
			require.Empty(t, refs)
		})
	}
}

func TestValidateChannelExpressions_Stateful(t *testing.T) {
	t.Parallel()

	t.Run("streams the channel observes", func(t *testing.T) {
		t.Parallel()
		defs := statefulDefs("Add(" + accumulate("s2", 1, `{step: 1}`) + ", 1)")
		require.NoError(t, ValidateChannelExpressions(protocol.NewOptsCache(), defs[1], 1))
	})

	t.Run("a stream the channel does not observe", func(t *testing.T) {
		t.Parallel()
		defs := statefulDefs(fmt.Sprintf(`%s(s9, nil, %q, {step: 1})`, testAccumulate, testKey(1)))
		err := ValidateChannelExpressions(protocol.NewOptsCache(), defs[1], 1)
		require.ErrorIs(t, err, ErrUnknownIdentifier)
		require.ErrorContains(t, err, `"s9"`)
	})
}

func TestStatefulCompiles(t *testing.T) {
	t.Parallel()

	// The checker runs after the patcher, so the compiled program reads the
	// rewritten identifier from the environment and never the function itself.
	expression := "Mul(" + accumulate("nil", 0x42, `{step: 1}`) + ", 2)"
	env := NewEnv(1)
	defer env.release()
	env["__f0"] = decimal.NewFromInt(21)
	got, err := evalDecimal(expression, env)
	require.NoError(t, err)
	assert.Equal(t, "42", got.String())
}

func TestProcessCalculatedStreamsWithState(t *testing.T) {
	t.Parallel()

	t.Run("accumulates across rounds", func(t *testing.T) {
		t.Parallel()
		defs := statefulDefs("Add(" + accumulate("s2", 1, `{step: "0.5"}`) + ", 1)")
		states := newMapStates()
		var got []string
		for round := range 3 {
			aggregates := statefulAggregates(int64(round+1), 1)
			processWithState(t, defs, aggregates, uint64(round+1), states)
			got = append(got, calculatedValue(t, aggregates, 1000))
		}
		// sum += 0.5*(s1+s2): 1, 2.5, 4.5; plus one.
		assert.Equal(t, []string{"2", "3.5", "5.5"}, got)
		assert.Equal(t, "4.5,3", string(states.m[accumulateKey(1)]))
		require.Len(t, states.keeps, 3)
		assert.Equal(t, map[FunctionStateKey]struct{}{accumulateKey(1): {}}, states.keeps[2])
	})

	t.Run("identical calls share one advance", func(t *testing.T) {
		t.Parallel()
		call := accumulate("nil", 1, `{step: 1}`)
		defs := statefulDefs(call, "Mul("+call+", 10)")
		states := newMapStates()
		for round := range 2 {
			aggregates := statefulAggregates(5, 0)
			processWithState(t, defs, aggregates, uint64(round+1), states)
			want := decimal.NewFromInt(int64(5 * (round + 1)))
			assert.Equal(t, want.String(), calculatedValue(t, aggregates, 1000))
			assert.Equal(t, want.Mul(decimal.NewFromInt(10)).String(), calculatedValue(t, aggregates, 1001))
		}
		assert.Equal(t, 2, states.puts, "one advance per key per round")
		assert.Equal(t, "10,2", string(states.m[accumulateKey(1)]))
	})

	t.Run("a mismatched call loses to the lower channel", func(t *testing.T) {
		t.Parallel()
		for name, other := range map[string]string{
			"config":        accumulate("nil", 1, `{step: 2}`),
			"second stream": accumulate("s2", 1, `{step: 1}`),
			"first stream":  fmt.Sprintf(`%s(s2, nil, %q, {step: 1})`, testAccumulate, testKey(1)),
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				defs := statefulDefs(accumulate("nil", 1, `{step: 1}`), other)
				states := newMapStates()
				aggregates := statefulAggregates(5, 7)
				round := runStatefulFunctions(logger.Test(t), defs, aggregates, 1, nil, states)

				winner := round.results[statefulSite{cid: 1, expr: 0, key: accumulateKey(1)}]
				require.NoError(t, winner.err)
				assert.Equal(t, "5", winner.value.String())
				loser := round.results[statefulSite{cid: 2, expr: 0, key: accumulateKey(1)}]
				require.ErrorIs(t, loser.err, ErrStatefulConflict)
				assert.Equal(t, 1, states.puts)
			})
		}
	})

	t.Run("the conflicting channel does not report", func(t *testing.T) {
		t.Parallel()
		defs := statefulDefs(accumulate("nil", 1, `{step: 1}`), accumulate("nil", 1, `{step: 2}`))
		aggregates := statefulAggregates(5, 7)
		processWithState(t, defs, aggregates, 1, newMapStates())
		assert.Equal(t, "5", calculatedValue(t, aggregates, 1000))
		assert.Empty(t, calculatedValue(t, aggregates, 1001))
	})

	t.Run("distinct keys in one channel bind separately", func(t *testing.T) {
		t.Parallel()
		cd := llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
			Streams:      medianStreams(1, 2),
			Opts: fmt.Appendf(nil, `{"abi":[{"type":"int256","expression":%q,"expressionStreamID":1000},{"type":"int256","expression":%q,"expressionStreamID":1001}]}`,
				accumulate("nil", 1, `{step: 1}`), accumulate("nil", 2, `{step: 3}`)),
		}
		aggregates := statefulAggregates(5, 7)
		processWithState(t, llotypes.ChannelDefinitions{1: cd}, aggregates, 1, newMapStates())
		assert.Equal(t, "5", calculatedValue(t, aggregates, 1000))
		assert.Equal(t, "15", calculatedValue(t, aggregates, 1001))
	})

	t.Run("a missing input carries state forward", func(t *testing.T) {
		t.Parallel()
		defs := statefulDefs(accumulate("s2", 1, `{step: 1}`))
		states := newMapStates()
		processWithState(t, defs, statefulAggregates(1, 1), 1, states)
		require.Equal(t, "2,1", string(states.m[accumulateKey(1)]))

		aggregates := protocol.StreamAggregates{1: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(1))}}
		round := runStatefulFunctions(logger.Test(t), defs, aggregates, 2, nil, states)
		require.ErrorIs(t, round.results[statefulSite{cid: 1, key: accumulateKey(1)}].err, ErrStatefulNoInput)
		processWithState(t, defs, aggregates, 2, states)
		assert.Empty(t, calculatedValue(t, aggregates, 1000))
		assert.Equal(t, "2,1", string(states.m[accumulateKey(1)]))

		aggregates = statefulAggregates(1, 1)
		processWithState(t, defs, aggregates, 3, states)
		assert.Equal(t, "4", calculatedValue(t, aggregates, 1000))
	})

	t.Run("a nil argument is a nil input", func(t *testing.T) {
		t.Parallel()
		defs := statefulDefs(accumulate("nil", 1, `{step: 1}`))
		cd := defs[1]
		cd.Streams = medianStreams(1)
		defs[1] = cd
		aggregates := protocol.StreamAggregates{1: {llotypes.AggregatorMedian: protocol.ToDecimal(decimal.NewFromInt(3))}}
		processWithState(t, defs, aggregates, 1, newMapStates())
		assert.Equal(t, "3", calculatedValue(t, aggregates, 1000))
	})

	t.Run("quote fields and timestamped values", func(t *testing.T) {
		t.Parallel()
		cd := llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
			Streams: []llotypes.Stream{
				{StreamID: 1, Aggregator: llotypes.AggregatorQuote},
				{StreamID: 2, Aggregator: llotypes.AggregatorMedian},
			},
			Opts: fmt.Appendf(nil, `{"abi":[{"type":"int256","expression":%q,"expressionStreamID":1000}]}`,
				fmt.Sprintf(`%s(s1_ask, s2, %q, {step: 1})`, testAccumulate, testKey(1))),
		}
		aggregates := protocol.StreamAggregates{
			1: {llotypes.AggregatorQuote: &protocol.Quote{Bid: decimal.NewFromInt(1), Benchmark: decimal.NewFromInt(2), Ask: decimal.NewFromInt(3)}},
			2: {llotypes.AggregatorMedian: &protocol.TimestampedStreamValue{ObservedAtNanoseconds: 1, StreamValue: protocol.ToDecimal(decimal.NewFromInt(10))}},
		}
		processWithState(t, llotypes.ChannelDefinitions{1: cd}, aggregates, 1, newMapStates())
		assert.Equal(t, "13", calculatedValue(t, aggregates, 1000))
	})

	t.Run("a value of the wrong type is no input", func(t *testing.T) {
		t.Parallel()
		defs := statefulDefs(accumulate("nil", 1, `{step: 1}`))
		aggregates := protocol.StreamAggregates{1: {llotypes.AggregatorMedian: &protocol.Quote{}}}
		round := runStatefulFunctions(logger.Test(t), defs, aggregates, 1, nil, newMapStates())
		require.ErrorIs(t, round.results[statefulSite{cid: 1, key: accumulateKey(1)}].err, ErrStatefulNoInput)
	})

	t.Run("a failing function carries state forward", func(t *testing.T) {
		t.Parallel()
		for name, flag := range map[string]string{"error": "fail", "oversized state": "oversize", "panic": "panic"} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				states := newMapStates()
				processWithState(t, statefulDefs(accumulate("nil", 1, `{step: 1}`)), statefulAggregates(1, 0), 1, states)
				require.Equal(t, "1,1", string(states.m[accumulateKey(1)]))

				defs := statefulDefs(accumulate("nil", 1, fmt.Sprintf(`{step: 1, %s: true}`, flag)))
				aggregates := statefulAggregates(1, 0)
				processWithState(t, defs, aggregates, 2, states)
				assert.Empty(t, calculatedValue(t, aggregates, 1000))
				assert.Equal(t, "1,1", string(states.m[accumulateKey(1)]), "state must be carried forward, not reset")
				assert.Equal(t, 1, states.puts)
			})
		}
	})

	t.Run("keys past the cap are denied, lowest channel first admitted", func(t *testing.T) {
		t.Parallel()
		expressions := make([]string, 0, protocol.MaxStatefulKeys+1)
		for i := range protocol.MaxStatefulKeys + 1 {
			// Keys descend as channel IDs ascend, so admission follows the
			// channel, not the key.
			expressions = append(expressions, fmt.Sprintf(`%s(s1, nil, "0x%064x", {step: 1})`, testAccumulate, 1000-i))
		}
		defs := statefulDefs(expressions...)
		states := newMapStates()
		aggregates := statefulAggregates(1, 0)
		round := runStatefulFunctions(logger.Test(t), defs, aggregates, 1, nil, states)

		require.Len(t, states.keeps, 1)
		assert.Len(t, states.keeps[0], protocol.MaxStatefulKeys)
		assert.Len(t, states.m, protocol.MaxStatefulKeys)
		var deniedKey [32]byte
		const deniedSuffix = 1000 - protocol.MaxStatefulKeys
		deniedKey[30], deniedKey[31] = deniedSuffix>>8, deniedSuffix&0xff
		last := llotypes.ChannelID(protocol.MaxStatefulKeys + 1)
		require.ErrorIs(t, round.results[statefulSite{cid: last, key: FunctionStateKey{Name: testAccumulate, Key: deniedKey}}].err, ErrStatefulKeyDenied)
		require.NoError(t, round.results[statefulSite{cid: 1, key: FunctionStateKey{Name: testAccumulate, Key: [32]byte{30: 0x03, 31: 0xe8}}}].err)
	})

	t.Run("keep drops keys no channel references", func(t *testing.T) {
		t.Parallel()
		states := newMapStates()
		processWithState(t, statefulDefs(accumulate("nil", 1, `{step: 1}`), accumulate("nil", 2, `{step: 1}`)), statefulAggregates(1, 0), 1, states)
		require.Len(t, states.m, 2)

		processWithState(t, statefulDefs(accumulate("nil", 2, `{step: 1}`)), statefulAggregates(1, 0), 2, states)
		assert.Equal(t, map[FunctionStateKey]struct{}{accumulateKey(2): {}}, states.keeps[1])
		assert.NotContains(t, states.m, accumulateKey(1))

		// Keep is called even when nothing calls a stateful function.
		processWithState(t, statefulDefs("Add(s1, s2)"), statefulAggregates(1, 0), 3, states)
		require.Len(t, states.keeps, 3)
		assert.Empty(t, states.keeps[2])
		assert.Empty(t, states.m)
	})

	t.Run("tombstoned channels do not keep their keys", func(t *testing.T) {
		t.Parallel()
		defs := statefulDefs(accumulate("nil", 1, `{step: 1}`))
		cd := defs[1]
		cd.Tombstone = true
		defs[1] = cd
		states := newMapStates()
		processWithState(t, defs, statefulAggregates(1, 0), 1, states)
		require.Len(t, states.keeps, 1)
		assert.Empty(t, states.keeps[0])
	})

	t.Run("fails closed without replicated state", func(t *testing.T) {
		t.Parallel()
		defs := statefulDefs("Add("+accumulate("nil", 1, `{step: 1}`)+", 1)", "Add(s1, s2)")

		aggregates := statefulAggregates(1, 2)
		ProcessCalculatedStreams(logger.Test(t), defs, aggregates, 1, protocol.NewOptsCache(), nil)
		assert.Empty(t, calculatedValue(t, aggregates, 1000))
		assert.Equal(t, "3", calculatedValue(t, aggregates, 1001))

		aggregates = statefulAggregates(1, 2)
		ProcessCalculatedStreamsWithDefinitionAppend(logger.Test(t), defs, aggregates, 1, protocol.NewOptsCache(), nil)
		assert.Empty(t, calculatedValue(t, aggregates, 1000))

		_, scalars, err := bindChannelHistory(&calculatedStreamOpts{ABI: []protocol.CalculatedStreamABI{{
			Expression: "Add(" + accumulate("nil", 1, `{step: 1}`) + ", 1)", ExpressionStreamID: 1000,
		}}}, 1, nil, map[llotypes.StreamID]llotypes.Aggregator{1: llotypes.AggregatorMedian}, nil)
		require.ErrorContains(t, err, "unavailable in this protocol version")
		assert.Empty(t, scalars)
	})

	t.Run("states advance before evaluation and independently of it", func(t *testing.T) {
		t.Parallel()
		// The expression fails to evaluate (division by zero), but the state
		// advanced: the commit rule is per key, not per report.
		defs := statefulDefs("Div(" + accumulate("nil", 1, `{step: 1}`) + ", Sub(s2, s2))")
		states := newMapStates()
		aggregates := statefulAggregates(1, 0)
		processWithState(t, defs, aggregates, 1, states)
		assert.Empty(t, calculatedValue(t, aggregates, 1000))
		assert.Equal(t, "1,1", string(states.m[accumulateKey(1)]))
	})
}

func TestProcessCalculatedStreamsWithState_Deterministic(t *testing.T) {
	t.Parallel()

	run := func() (map[llotypes.StreamID]string, map[FunctionStateKey]string) {
		expressions := make([]string, 0, 64)
		for c := range 64 {
			switch c % 3 {
			case 0:
				expressions = append(expressions, accumulate("s2", byte(c%8), `{step: 1}`))
			case 1:
				expressions = append(expressions, "Add("+accumulate("s2", byte(c%8), `{step: 1}`)+", Avg(History(s1, 4)))")
			case 2:
				expressions = append(expressions, accumulate("nil", byte(c%8), `{step: 2}`))
			}
		}
		defs := statefulDefs(expressions...)
		_, _, reader := concurrentFixture(t, 0)
		states := newMapStates()
		var aggregates protocol.StreamAggregates
		for round := range 4 {
			aggregates = statefulAggregates(int64(round), 3)
			ProcessCalculatedStreamsWithState(logger.Nop(), defs, aggregates, concurrentAnchorNs, protocol.NewOptsCache(), reader, states)
		}
		out := map[FunctionStateKey]string{}
		for k, v := range states.m {
			out[k] = string(v)
		}
		return snapshot(t, aggregates), out
	}

	wantValues, wantStates := run()
	require.NotEmpty(t, wantValues)
	for range 8 {
		values, states := run()
		require.Equal(t, wantValues, values)
		require.Equal(t, wantStates, states)
	}
}

func TestProcessCalculatedStreamsDryRun_Stateful(t *testing.T) {
	t.Parallel()

	require.NoError(t, ProcessCalculatedStreamsDryRun("Add("+accumulate("s2", 1, `{step: "0.5"}`)+", 1)"))
	require.NoError(t, ProcessCalculatedStreamsDryRun(accumulate("nil", 1, `{step: 1}`)))
	require.Error(t, ProcessCalculatedStreamsDryRun(accumulate("nil", 1, `{step: 1, fail: true}`)))
}

// FuzzProcessCalculatedStreamsWithState runs the same round twice from the same
// state and requires the same aggregates and the same state: a stateful step
// that depended on scheduling or map order would split oracles.
func FuzzProcessCalculatedStreamsWithState(f *testing.F) {
	for _, expression := range []string{
		accumulate("nil", 1, `{step: 1}`),
		accumulate("s2", 1, `{step: "0.25"}`),
		"Add(" + accumulate("nil", 1, `{step: 1}`) + ", " + accumulate("s2", 2, `{step: 1}`) + ")",
		"Div(" + accumulate("nil", 1, `{step: 1}`) + ", Avg(History(s1, 3)))",
		accumulate("nil", 1, `{step: 1, fail: true}`),
		fmt.Sprintf(`%s(nil, %q, {d: Duration("1s")})`, testProbe, testKey(9)),
		"Count(" + accumulate("nil", 1, `{step: 1}`) + ")",
		"Add(__f0, 1)",
	} {
		f.Add(expression)
	}

	f.Fuzz(func(t *testing.T, expression string) {
		run := func() (map[string]string, map[FunctionStateKey]string) {
			states := newMapStates()
			var out map[string]string
			for round := range 2 {
				defs, aggregates := fuzzRound(expression)
				ProcessCalculatedStreamsWithState(logger.Nop(), defs, aggregates, fuzzAnchorNs+uint64(round), protocol.NewOptsCache(), fuzzHistoryReader{seed: 3, scale: 0}, states)
				out = map[string]string{}
				for sid, byAggregator := range aggregates {
					for aggregator, value := range byAggregator {
						d, ok := value.(*protocol.Decimal)
						require.True(t, ok)
						out[fmt.Sprintf("%d/%d", sid, aggregator)] = d.Decimal().String()
					}
				}
			}
			got := map[FunctionStateKey]string{}
			for k, v := range states.m {
				got[k] = string(v)
			}
			return out, got
		}
		values1, states1 := run()
		values2, states2 := run()
		require.Equal(t, values1, values2)
		require.Equal(t, states1, states2)
	})
}
