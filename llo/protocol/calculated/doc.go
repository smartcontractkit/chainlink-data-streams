// Package calculated evaluates the expression language used by
// EVMABIEncodeUnpackedExpr channels to derive new stream values from observed
// ones.
//
// It is shared by every plugin version, so anything here that changes an output
// changes it for already-deployed DONs.
//
// # Expressions
//
// An expression is an expr-lang expression evaluated against an environment of
// stream values and functions, and must evaluate to a decimal. Builtins are
// disabled, so only the functions registered in defaultEnv, and any registered
// stateful functions (see below), are callable.
//
// Streams are named by identifier: s10001 for a scalar stream, and
// s10001_bid / s10001_benchmark / s10001_ask for a quote stream. A quote has no
// bare value — s10001 alone is not bound for a quote stream. s10001_timestamp is
// bound for timestamped streams. Only streams the channel declares are in scope.
//
//	Div(Add(s1, s2), s3)
//
// # Stream history
//
// History(<stream identifier>, <depth>) reads the last <depth> agreed values of a
// stream:
//
//	Avg(History(s10001, 10))
//	EMA(History(s10001, 50), 20)
//	TWAP(History(s10001, 600), {window: Duration("5m"), minSamples: 240,
//	                            maxHeadGap: 30, maxInteriorGap: 10, maxTailGap: 30})
//
// The call is both the declaration of how much history to persist and the read of
// it. There is no separate configuration: the depth kept for a stream is the
// deepest any live channel asks for.
//
// It is resolved at compile time, not called at run time — the AST is rewritten
// so each call becomes an identifier bound to the loaded window (history_ast.go).
// Two consequences: both arguments must be literal (a bare stream identifier and
// an integer), and the depth is known before evaluation, which is what lets the
// plugin know how much to keep.
//
// History requires replicated state, so it works only on protocol versions that
// have it. On v30 an expression using History fails closed: no value, and the
// channel does not report.
//
// # Stateful functions
//
// A stateful function keeps opaque state between rounds, under a 32-byte key
// named in the expression:
//
//	Name(<stream | nil>..., "0x<64 hex digits>", {<literal configuration>})
//
// The engine ships none. Other packages register them from init() with
// RegisterStatefulFunction (stateful.go), which declares how many stream
// arguments a function takes and which may be nil, how its configuration is
// parsed into canonical bytes, and how one round advances its state. The
// registry is sealed by the first analysis, so whether an expression is valid
// never depends on when it was analyzed. Every node of a DON must register the
// same functions with the same behaviour: the state is replicated, and a node
// that computes it differently diverges.
//
// Like History, a call is a compile-time form. Every argument must be literal —
// bare stream identifiers or nil, a key string, and a map of integer, decimal
// string, bool and Duration("...") literals — and the call is rewritten into an
// identifier (__f<N>, reserved in source) that is bound to its value. Its value
// is a scalar: it may be used anywhere a number may, including Avg, Sum, Min and
// Max over scalars, but not as a history window. An expression may make at most
// MaxStatefulCallsPerExpression calls, and may not name the same key twice.
//
// Each round, before any expression is evaluated, the plugin's state is advanced
// once per key, however many call sites name it:
//
//  1. The call sites of every live expression channel are collected in
//     ascending channel ID order.
//  2. Keys are admitted in order of the lowest channel referencing them, up to
//     MaxStatefulKeys. Only admitted keys keep their state; calls naming any
//     other key fail with ErrStatefulKeyDenied.
//  3. The earliest call naming a key wins it. A later call with a different
//     configuration, or reading a different stream, field or aggregation, fails
//     with ErrStatefulConflict.
//  4. The winner's inputs are read from the round's observed aggregates. If one
//     has no value, nothing is computed, the state is carried forward and every
//     call naming the key fails with ErrStatefulNoInput.
//  5. The function advances the key. On error nothing is written, so the
//     previous state is carried forward, not reset.
//
// A failed call stops its channel's later expressions, exactly as an
// unsatisfiable History window does, and the channel does not report.
//
// Sharing a key is deliberate. The supported way to change a calculated channel
// is to add a new one and retire the old one, and both are live for a while; if
// they name the same key with identical arguments they share one state, and the
// new channel continues where the old one is. To change a live key's
// configuration, edit the channel that owns it in place: a second channel naming
// the key with a different configuration loses to the existing one. Conflicts
// are detected per round, not when a definition is admitted, because static
// validation sees one channel at a time.
//
// A key's state advances whenever its function succeeds, whether or not any
// channel naming it reports that round. Registered functions must therefore be
// cadence-invariant: advancing over one long interval and over many short ones
// covering it must agree, because which rounds report is not something a
// function can see.
//
// Stateful functions require replicated state. ProcessCalculatedStreams and the
// v30 plugin have none, and an expression calling one fails closed there.
//
// # Functions
//
// Scalar functions, unchanged by history: Add, Sub, Mul, Div, Pow, Sqrt, Ln, Log,
// Abs, Round, Ceil, Floor, Duration, IsZero, IsNegative, IsPositive, and the
// comparisons EQ/Equal, GT/GreaterThan, GTE/GreaterThanOrEqual, LT/LessThan,
// LTE/LessThanOrEqual.
//
// Accepting either a history window or a list of scalars: Avg, Sum, Min, Max. The
// two forms cannot be mixed — Avg(History(s1, 10), s2) is ambiguous about whether
// the scalar is another sample or a weight, so it is rejected.
//
// Window-only:
//
//	Count      number of values
//	First      oldest value
//	Last       newest value (the value this round agreed on)
//	Median     middle value; mean of the two middles for an even length
//	Variance   population variance
//	Stddev     population standard deviation
//	Delta      newest minus oldest
//	PctChange  (newest - oldest) / oldest, as a fraction: 0.05 is a 5% rise
//	Spread     maximum minus minimum
//	SMA(w, n)  simple mean of the newest n
//	WMA(w, n)  linearly weighted, newest weighted n and the oldest of the n weighted 1
//	EMA(w, n)  seeded with the mean of the oldest n, then alpha = 2/(n+1) newest-ward
//	TWAP(w, c) time-weighted average price over c.window, filling gaps by type
//
// A window may only be passed directly to one of these. Add(History(s1, 10), 2) is
// rejected when the expression is validated, not left to fail during evaluation.
//
// # Warmup
//
// A window is readable only once it holds at least the requested depth. Until
// then the expression is not evaluated, no value is written, and the channel is
// not reportable — so its coverage watermark does not advance and no gap is
// falsely claimed.
//
// The operational consequence: adding a History call to a live channel, or
// raising its depth, stops that channel reporting until the window fills. Deploy
// the change as a NEW channel, wait for its history to be satisfied, then retire
// the old one. Lowering a depth takes effect the next round with no gap.
//
// # Limits
//
// Depth per (stream, aggregator) pair, the number of such pairs, the per-round
// byte budget and the per-record size are all bounded by constants in
// llo/protocol/limits.go. They are hardcoded because they determine persisted
// state and so must not vary per node.
//
// An expression is itself bounded: its length, its AST node count and how many
// a channel may declare (MaxExpressionBytes, MaxExpressionNodes,
// MaxExpressionsPerChannel). The node count is what bounds recursion, since
// parsing and the AST walks over it are recursive. These are passed explicitly
// to the parser and compiler rather than left to expr-lang's own defaults,
// because every node must reject the same expression.
//
// A pair denied history because a cap was reached gets none at all, and channels
// reading it do not report. There is no silently shortened window.
//
// # Evaluation
//
// A round runs in three phases: prepare, evaluate, apply.
//
// Prepare is sequential. It reads everything shared — the opts cache, the round's
// stream aggregates, and the HistoryReader, whose one-read-per-pair memoization
// is stateful and so cannot be driven from several goroutines. It hands each
// channel a fully materialized input: an environment and its bound windows.
//
// Evaluate is pure and runs on a small worker pool, one channel per unit of work.
// Nothing it reads is shared and it writes only its own result slot, so no
// synchronization is needed beyond waiting for the workers. Rounds whose total
// work is small enough that dispatching would cost more than evaluating run
// inline instead.
//
// Apply is sequential and walks channels in ascending channel ID order, writing
// aggregates and logging failures. The order is fixed there, not inherited from
// the worker pool, which is what keeps the outcome independent of scheduling.
//
// Channel definitions are not written. Which calculated streams a channel
// reports is derived from its opts by protocol.EffectiveStreams, so evaluation
// writes no channel definitions. The only replicated state it produces is the
// state of stateful functions, handed back through the plugin-owned
// FunctionStates (see Stateful functions); persisting it is the plugin's job,
// as storing history is. v3.0 is the exception: it commits
// channel definitions in its outcome and so keeps appending to them, via
// ProcessCalculatedStreamsWithDefinitionAppend.
//
// # Determinism
//
// Expression results become consensus values, so identical inputs must give
// bit-identical output on every node. See decimalmath.go: no float64 anywhere in
// the calculation, no reliance on decimal.DivisionPrecision (a mutable global),
// fixed rounding at every step of an iterative calculation, and logarithms and
// exponentials of our own, since shopspring/decimal's are not concurrency-safe.
//
// Div and Avg are pinned to the precision they have always effectively used (16);
// functions added with stream history use 18. Changing the former would move the
// trailing digits of every existing calculated stream.
//
// # Validation
//
// ValidateExpression and ValidateChannelExpressions apply every static rule
// without evaluating anything, and are what a report codec's VerifyForAdmission
// should call so an unusable definition cannot reach consensus. They belong there
// rather than in Verify because Verify also runs against already-committed
// definitions, and rejecting one of those stops an oracle from observing at all.
// ProcessCalculatedStreamsDryRun goes further, evaluating against synthesized
// inputs, and is for offline configuration tooling.
package calculated
