package calculated

import (
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/expr-lang/expr/ast"
	"github.com/shopspring/decimal"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// StatefulFunction is a calculated-stream function that keeps opaque state
// between rounds, keyed by a 32-byte key literal in the expression:
//
//	Name(<stream | nil> × StreamArgs, "<0x + 64 hex>", {<literal config>})
//
// Like History it is a compile-time form rather than a runtime function. The
// call is recovered from the AST and rewritten into an identifier, and the
// plugin advances each key's state once per round, before any expression is
// evaluated, binding the value it returns to that identifier. Every argument is
// therefore literal: the streams the function reads, the key its state lives
// under and its configuration are all fixed by the expression, which is what
// lets every node agree on them from the replicated channel definitions alone.
//
// Functions are registered by name with RegisterStatefulFunction. The engine
// knows nothing about what a function computes: it hands Eval the round's
// inputs, the round's observation timestamp, the configuration ParseConfig
// encoded, and the state the previous successful Eval returned.
type StatefulFunction struct {
	// Name is how expressions call the function. It must match
	// ^[A-Z][A-Za-z0-9]*$, be at most protocol.MaxStatefulFunctionNameBytes
	// long and must not name a built-in function.
	Name string
	// StreamArgs is the number of stream arguments, 1 to
	// maxStatefulStreamArgs.
	StreamArgs int
	// NilableArgs says, per stream argument, whether nil may be passed in its
	// place. len(NilableArgs) must equal StreamArgs.
	NilableArgs []bool
	// ParseConfig validates the literal configuration map and returns its
	// canonical encoding. Equal configurations MUST give equal bytes: they are
	// what call sites sharing a key are compared on. nilArgs[i] is true where
	// stream argument i is nil.
	//
	// The values in fields are what the literal parses to: int, bool, string,
	// float64, or time.Duration for a Duration("...") call.
	ParseConfig func(fields map[string]any, nilArgs []bool) ([]byte, error)
	// Eval advances one key by one round. It must be pure and deterministic:
	// its result becomes consensus state. inputs[i] is nil where argument i is
	// nil; state is nil on the first run (and when the previous Eval returned
	// empty state); len(newState) must not exceed
	// protocol.MaxStatefulStateBytes.
	Eval func(inputs []*decimal.Decimal, nowNanos uint64, config, state []byte) (decimal.Decimal, []byte, error)
}

// maxStatefulStreamArgs bounds the stream arguments of a stateful function.
const maxStatefulStreamArgs = 4

// statefulFunctionName is the form a registered name must take. Upper camel
// case keeps registered names disjoint from stream identifiers (s<N>), from
// observations_timestamp and from let bindings, which by convention are lower
// case.
var statefulFunctionName = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)

var (
	// ErrStatefulKeyDenied is returned for a call whose key was not admitted
	// this round because protocol.MaxStatefulKeys keys were admitted before it.
	ErrStatefulKeyDenied = errors.New("stateful function key denied")
	// ErrStatefulConflict is returned for a call that shares its key with a
	// call in a lower channel (or earlier in the same channel) but differs from
	// it in its configuration or stream arguments. The earliest call wins and
	// the others fail.
	ErrStatefulConflict = errors.New("stateful function call conflicts with an earlier call using the same key")
	// ErrStatefulNoInput is returned for a call whose stream inputs have no
	// value this round. The key's state is carried forward unchanged.
	ErrStatefulNoInput = errors.New("stateful function input unavailable")
)

// statefulRegistry holds the registered stateful functions.
//
// It is sealed by the first lookup, which is the first analysis or compilation
// of any expression. From then on it is read without locking and never
// written: whether an expression analyzes must not depend on when it was
// analyzed, and a cached analysis would otherwise go stale. Registration is
// meant for init(), which every package completes before any expression is
// analyzed.
type statefulRegistry struct {
	mu     sync.Mutex
	sealed atomic.Bool
	fns    map[string]*StatefulFunction
}

func newStatefulRegistry() *statefulRegistry {
	return &statefulRegistry{fns: map[string]*StatefulFunction{}}
}

// statefulFunctions is the process-wide registry.
var statefulFunctions = newStatefulRegistry()

// RegisterStatefulFunction makes fn callable from expressions.
//
// It panics on an invalid definition, on a name already registered or reserved
// by a built-in function, and when called after the registry is sealed by the
// first expression analysis or compilation. Call it from init().
//
// Every node of a DON must register the same functions with the same
// behaviour: a function's state is replicated, so a node computing it
// differently diverges from the others.
func RegisterStatefulFunction(fn StatefulFunction) {
	if err := statefulFunctions.register(fn); err != nil {
		panic(err)
	}
}

func (r *statefulRegistry) register(fn StatefulFunction) error {
	if err := validateStatefulFunction(fn); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sealed.Load() {
		return fmt.Errorf("stateful function %s registered after the first expression was analyzed; register from init()", fn.Name)
	}
	if _, ok := r.fns[fn.Name]; ok {
		return fmt.Errorf("stateful function %s is already registered", fn.Name)
	}
	fn.NilableArgs = append([]bool(nil), fn.NilableArgs...)
	r.fns[fn.Name] = &fn
	return nil
}

// lookup returns the function registered under name, sealing the registry.
func (r *statefulRegistry) lookup(name string) (*StatefulFunction, bool) {
	if !r.sealed.Load() {
		r.mu.Lock()
		r.sealed.Store(true)
		r.mu.Unlock()
	}
	fn, ok := r.fns[name]
	return fn, ok
}

func validateStatefulFunction(fn StatefulFunction) error {
	if !statefulFunctionName.MatchString(fn.Name) {
		return fmt.Errorf("stateful function name %q must match %s", fn.Name, statefulFunctionName)
	}
	if len(fn.Name) > protocol.MaxStatefulFunctionNameBytes {
		return fmt.Errorf("stateful function name %q exceeds %d bytes", fn.Name, protocol.MaxStatefulFunctionNameBytes)
	}
	if _, ok := defaultEnv[fn.Name]; ok || fn.Name == HistoryFunctionName {
		return fmt.Errorf("stateful function name %q is reserved by a built-in function", fn.Name)
	}
	if fn.StreamArgs < 1 || fn.StreamArgs > maxStatefulStreamArgs {
		return fmt.Errorf("stateful function %s: StreamArgs must be between 1 and %d, got %d", fn.Name, maxStatefulStreamArgs, fn.StreamArgs)
	}
	if len(fn.NilableArgs) != fn.StreamArgs {
		return fmt.Errorf("stateful function %s: NilableArgs has %d entries, expected %d", fn.Name, len(fn.NilableArgs), fn.StreamArgs)
	}
	if fn.ParseConfig == nil || fn.Eval == nil {
		return fmt.Errorf("stateful function %s: ParseConfig and Eval are required", fn.Name)
	}
	return nil
}

// lookupStatefulFunction returns the registered function called name.
func lookupStatefulFunction(name string) (*StatefulFunction, bool) {
	return statefulFunctions.lookup(name)
}

// FunctionStateKey identifies one key's state: the function and the 32-byte
// key named in the expression. Two functions may use the same key without
// sharing state.
type FunctionStateKey struct {
	Name string
	Key  [32]byte
}

func (k FunctionStateKey) String() string {
	return k.Name + "/0x" + hex.EncodeToString(k.Key[:])
}

// less orders keys by name, then by key bytes.
func (k FunctionStateKey) less(o FunctionStateKey) bool {
	if k.Name != o.Name {
		return k.Name < o.Name
	}
	return string(k.Key[:]) < string(o.Key[:])
}

// FunctionStates is the plugin-owned state of stateful functions for one round.
// A nil FunctionStates means the protocol version has no replicated state, and
// every expression calling a stateful function fails closed: no value, and the
// channel does not report.
//
// Calls are made from a single goroutine.
type FunctionStates interface {
	// Get returns a key's state as of the start of the round, or nil if it
	// has none. The returned slice must not be modified.
	Get(k FunctionStateKey) ([]byte, error)
	// Put records a key's new state. The caller does not modify state after
	// the call.
	Put(k FunctionStateKey, state []byte)
	// Keep declares the complete set of keys whose state survives the round.
	// It is called exactly once per round, before any Get or Put, even when
	// the set is empty; state for any other key is dropped.
	Keep(keys map[FunctionStateKey]struct{})
}

// StatefulStreamRef is one stream argument of a stateful function call: which
// stream, and which field of its value.
type StatefulStreamRef struct {
	StreamID llotypes.StreamID
	Field    Field
}

func (r StatefulStreamRef) String() string {
	return fmt.Sprintf("s%d%s", r.StreamID, r.Field.suffix())
}

// StatefulRef is one stateful function call recovered from an expression.
type StatefulRef struct {
	Name string
	Key  [32]byte
	// Streams holds one entry per stream argument, nil where nil was passed.
	Streams []*StatefulStreamRef
	// Config is the canonical configuration ParseConfig returned.
	Config []byte

	// envName is the identifier the call is rewritten to.
	envName string
}

// StateKey returns the key the call's state is stored under.
func (r StatefulRef) StateKey() FunctionStateKey {
	return FunctionStateKey{Name: r.Name, Key: r.Key}
}

// AnalyzeExpressionStateful returns the stateful function calls an expression
// makes, in source order. Like AnalyzeExpressionHistory it is a pure function
// of the expression string, and an expression misusing a stateful function
// returns ErrHistoryExpression and no references.
//
// The returned slice is shared with the analysis cache: callers must not modify
// it.
func AnalyzeExpressionStateful(expression string) ([]StatefulRef, error) {
	entry := historyAnalysisCache.entry(expression)
	return entry.stateful, entry.err
}

var (
	// reservedStatefulName matches the identifier namespace stateful calls are
	// rewritten into. Like the history namespace, a source identifier in it
	// could impersonate a binding that was never declared.
	reservedStatefulName = regexp.MustCompile(`__f\d+$`)

	// scalarListFunctions are the range-accepting functions that also take a
	// list of scalars, and so may be passed a stateful call's value.
	scalarListFunctions = map[string]bool{"Avg": true, "Sum": true, "Min": true, "Max": true}
)

// statefulEnvName is the identifier the n-th stateful call of an expression is
// rewritten to. It is positional: analysis and compilation walk the same tree
// in the same order, so both arrive at the same name for the same call.
func statefulEnvName(n int) string {
	return "__f" + strconv.Itoa(n)
}

// rewriteStateful validates one stateful function call and replaces it with its
// identifier. On any validation failure the node is left untouched and the
// error is recorded.
func (p *historyPatcher) rewriteStateful(node *ast.Node, call *ast.CallNode, fn *StatefulFunction) {
	p.statefulCallees[fn.Name]++
	p.statefulCalls++
	if p.statefulCalls > protocol.MaxStatefulCallsPerExpression {
		p.errorf("expression makes more than %d stateful function calls", protocol.MaxStatefulCallsPerExpression)
		return
	}
	if want := fn.StreamArgs + 2; len(call.Arguments) != want {
		p.errorf("%s takes exactly %d arguments (%d stream identifiers, a key and a configuration), got %d",
			fn.Name, want, fn.StreamArgs, len(call.Arguments))
		return
	}

	streams := make([]*StatefulStreamRef, fn.StreamArgs)
	nilArgs := make([]bool, fn.StreamArgs)
	for i := range fn.StreamArgs {
		arg := call.Arguments[i]
		if _, ok := arg.(*ast.NilNode); ok {
			if !fn.NilableArgs[i] {
				p.errorf("%s: argument %d may not be nil", fn.Name, i+1)
				return
			}
			nilArgs[i] = true
			continue
		}
		ref, err := statefulStreamArgument(arg)
		if err != nil {
			p.errorf("%s: argument %d: %s", fn.Name, i+1, err)
			return
		}
		streams[i] = &ref
	}

	key, err := statefulKeyLiteral(call.Arguments[fn.StreamArgs])
	if err != nil {
		p.errorf("%s: %s", fn.Name, err)
		return
	}
	for _, existing := range p.stateful {
		if existing.Name == fn.Name && existing.Key == key {
			p.errorf("%s: key 0x%x is used more than once in the expression", fn.Name, key)
			return
		}
	}

	configNode, ok := call.Arguments[fn.StreamArgs+1].(*ast.MapNode)
	if !ok {
		p.errorf("%s: configuration must be a map literal, got %s", fn.Name, describeNode(call.Arguments[fn.StreamArgs+1]))
		return
	}
	fields, err := statefulLiteralConfig(configNode)
	if err != nil {
		p.errorf("%s: configuration: %s", fn.Name, err)
		return
	}
	config, err := fn.ParseConfig(fields, nilArgs)
	if err != nil {
		p.errorf("%s: configuration: %s", fn.Name, err)
		return
	}

	ref := StatefulRef{
		Name:    fn.Name,
		Key:     key,
		Streams: streams,
		Config:  config,
		envName: statefulEnvName(len(p.stateful)),
	}
	p.stateful = append(p.stateful, ref)

	ast.Patch(node, &ast.IdentifierNode{Value: ref.envName})
	p.statefulNodes[*node] = true
}

// statefulStreamArgument parses a stream argument: a bare stream identifier,
// with an optional quote field. A timestamp is not a value a function can
// advance over, so it is refused.
func statefulStreamArgument(node ast.Node) (StatefulStreamRef, error) {
	id, ok := node.(*ast.IdentifierNode)
	if !ok {
		return StatefulStreamRef{}, fmt.Errorf("must be a stream identifier such as s10001 or nil, got %s", describeNode(node))
	}
	match := streamIdentifier.FindStringSubmatch(id.Value)
	if match == nil {
		return StatefulStreamRef{}, fmt.Errorf("%q is not a stream identifier", id.Value)
	}
	if match[2] == "timestamp" {
		return StatefulStreamRef{}, fmt.Errorf("%q: _timestamp cannot be passed to a stateful function", id.Value)
	}
	field, ok := fieldFromSuffix(match[2])
	if !ok {
		return StatefulStreamRef{}, fmt.Errorf("unsupported stream field %q", match[2])
	}
	streamID, err := strconv.ParseUint(match[1], 10, 32)
	if err != nil {
		return StatefulStreamRef{}, fmt.Errorf("stream ID %q is out of range: %s", match[1], err)
	}
	return StatefulStreamRef{StreamID: llotypes.StreamID(streamID), Field: field}, nil
}

// statefulKeyLiteral parses the key argument: a string literal of 0x followed
// by 64 hex digits. Case is not significant; the decoded bytes are the key.
func statefulKeyLiteral(node ast.Node) ([32]byte, error) {
	var key [32]byte
	s, ok := node.(*ast.StringNode)
	if !ok {
		return key, fmt.Errorf("key must be a string literal of 0x followed by 64 hex digits, got %s", describeNode(node))
	}
	digits, ok := strings.CutPrefix(s.Value, "0x")
	if !ok || len(digits) != 2*len(key) {
		return key, fmt.Errorf("key %q must be 0x followed by 64 hex digits", s.Value)
	}
	if _, err := hex.Decode(key[:], []byte(digits)); err != nil {
		return key, fmt.Errorf("key %q is not hex: %s", s.Value, err)
	}
	return key, nil
}

// statefulLiteralConfig returns the values of a configuration map literal. Every
// value must be a literal: the configuration is part of what call sites sharing
// a key are compared on, so it has to be known without evaluating anything.
func statefulLiteralConfig(config *ast.MapNode) (map[string]any, error) {
	fields := make(map[string]any, len(config.Pairs))
	for _, pair := range config.Pairs {
		kv, ok := pair.(*ast.PairNode)
		if !ok {
			return nil, fmt.Errorf("unexpected %s in map literal", describeNode(pair))
		}
		name, ok := kv.Key.(*ast.StringNode)
		if !ok {
			return nil, fmt.Errorf("keys must be literal, got %s", describeNode(kv.Key))
		}
		if _, dup := fields[name.Value]; dup {
			return nil, fmt.Errorf("key %q appears more than once", name.Value)
		}
		value, err := statefulLiteralValue(kv.Value)
		if err != nil {
			return nil, fmt.Errorf("%s: %s", name.Value, err)
		}
		fields[name.Value] = value
	}
	return fields, nil
}

// statefulLiteralValue returns a configuration value as the literal parses to:
// int, float64, string, bool, or time.Duration for Duration("...").
func statefulLiteralValue(node ast.Node) (any, error) {
	if v, ok := integerLiteral(node); ok {
		return v, nil
	}
	switch n := node.(type) {
	case *ast.FloatNode:
		return n.Value, nil
	case *ast.UnaryNode:
		if f, ok := n.Node.(*ast.FloatNode); ok && n.Operator == "-" {
			return -f.Value, nil
		}
	case *ast.StringNode:
		return n.Value, nil
	case *ast.BoolNode:
		return n.Value, nil
	case *ast.CallNode:
		callee, ok := n.Callee.(*ast.IdentifierNode)
		if ok && callee.Value == "Duration" && len(n.Arguments) == 1 {
			if arg, ok := n.Arguments[0].(*ast.StringNode); ok {
				d, err := ParseDuration(arg.Value)
				if err != nil {
					return nil, err
				}
				return d, nil
			}
		}
	}
	return nil, fmt.Errorf("value must be a literal (integer, decimal string, bool, or Duration(\"...\")), got %s", describeNode(node))
}
