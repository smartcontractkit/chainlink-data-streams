package protocol

import "github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"

// Additional limits so we can more effectively bound the size of observations
// NOTE: These are hardcoded because these exact values are relied upon as a
// property of coming to consensus, it's too dangerous to make these
// configurable on a per-node basis. It may be possible to add them to the
// OffchainConfig if they need to be changed dynamically and in a
// backwards-compatible way.
//
// These LLO-protocol limits are shared across all plugin versions.
const (
	// MaxReportCount is the maximum number of reports (and therefore channels)
	// supported. CAREFUL! If we ever accidentally exceed this e.g. through too
	// many channels/streams, the protocol will halt.
	// https://smartcontract-it.atlassian.net/browse/MERC-6468
	MaxReportCount = ocr3types.MaxMaxReportCount

	// Maximum amount of channels that can be removed per round (if more than
	// this need to be removed, they will be removed in batches until
	// everything is up-to-date)
	MaxObservationRemoveChannelIDsLength = 5
	// Maximum amount of channels that can be added/updated per round (if more
	// than this need to be added, they will be added in batches until
	// everything is up-to-date)
	MaxObservationUpdateChannelDefinitionsLength = 5
	// Maximum number of streams that can be observed per round
	MaxObservationStreamValuesLength = 10_000
	// MaxObservationSupportedReportFormatsLength bounds the report formats an
	// observation may advertise support for. A real codec map holds a handful
	// of entries; the headroom keeps the bound from needing revision while
	// still stopping a peer from padding its observation.
	MaxObservationSupportedReportFormatsLength = 32
	// MaxObservationPredecessorSignersLength bounds the predecessor signer set
	// an observation may carry. libocr allows at most types.MaxOracles signers
	// in a config, so anything longer cannot be a real predecessor config.
	MaxObservationPredecessorSignersLength = 31
	// MaxPredecessorSignerBytes bounds one onchain public key in that set. The
	// largest key any supported chain uses is well under this; the headroom
	// stops a peer from padding its observation with oversized entries.
	MaxPredecessorSignerBytes = 128
	// MaxAttestedRetirementReportBytes bounds the attested predecessor
	// retirement report an observation may carry. Every oracle hashes it once
	// per signature while verifying, so the cap stops a peer from padding it up
	// to the observation limit. The largest honest one, MaxRetirementReportChannels
	// entries signed by MaxObservationPredecessorSignersLength oracles, encodes
	// to about 137 KiB.
	MaxAttestedRetirementReportBytes = 192 << 10
	// Maximum allowed number of streams per channel
	MaxStreamsPerChannel = 10_000
	// MaxDecimalExponent bounds the absolute value of the base-10 exponent of
	// any decimal decoded from an untrusted source (peer observations, stored
	// state etc).
	// Stream values need only a couple of dozen decimal places, so this
	// leaves enough headroom.
	MaxDecimalExponent = 1_000
	// MaxDecimalCoefficientBits bounds the coefficient of a decimal carried by
	// an observation, which MaxDecimalExponent does not: the exponent says where
	// the point sits, not how many digits precede it, so a value with a legal
	// exponent can still carry an arbitrarily long coefficient and be
	// arbitrarily large on the wire.
	//
	// 192 bits is 58 decimal digits, derived from MaxHistoryRecordBytes. A
	// timestamped quote, the largest shape decode admits at one nesting level,
	// carrying three coefficients at this bound measures 125 B as a history
	// record, the most that fits the 128 B per-record limit. One step up
	// (224 bits) measures 137 B, which observation decode would accept and
	// history would then refuse, leaving a gap in the series for a value the
	// round agreed on. Asserted by TestDecimalCoefficientBoundFitsHistoryRecord.
	//
	// The timestamped quote is a conservative worst case. v31 observation
	// validation only admits a timestamped value wrapping a Decimal, so the
	// largest value that reaches history is a quote at this bound, 109 B.
	//
	// For scale, the fixtures in the size table below are 57 bits (an 18-digit
	// price) and 124 bits (38 digits), so this is ~3x and ~1.5x those.
	// Increasing this limit needs to move this constant and MaxHistoryRecordBytes together.
	//
	// Enforced at observation decode (see UnmarshalObservedProtoStreamValue).
	MaxDecimalCoefficientBits = 192
	// MaxStreamValueNesting bounds how deeply a stream value may nest another.
	// Only TimestampedStreamValue nests, and only one level is meaningful, so
	// this exists to stop untrusted bytes crafted to nest from driving
	// unbounded recursion. Enforced during unmarshal, which is where the
	// recursion lives (see unmarshalProtoStreamValue).
	MaxStreamValueNesting = 4

	// MaxOutcomeChannelDefinitionsLength is the maximum number of channels that
	// can be supported
	MaxOutcomeChannelDefinitionsLength = MaxReportCount

	// MaxRetirementReportChannels bounds the ValidAfterNanoseconds entries a
	// decoded retirement report may carry. v30 keeps a removed channel's
	// watermark until an explicit removal vote, so an honest report can exceed
	// the live channel count. Twice the definitions cap leaves room for that
	// without rejecting a legitimate handover.
	MaxRetirementReportChannels = 2 * MaxOutcomeChannelDefinitionsLength

	// MaxTotalStreamEntries bounds the sum of len(cd.Streams) over the whole
	// definition set.
	//
	// The per-channel and per-set caps do not bound this between them:
	// MaxStreamsPerChannel times MaxOutcomeChannelDefinitionsLength permits
	// 20 million entries, and MaxObservationStreamValuesLength counts only
	// DISTINCT stream IDs, so the same stream listed by many channels costs
	// nothing against it. Every entry is carried in the channel-definitions
	// record and again in the precursor, so the total is what those sizes
	// actually depend on.
	//
	// 50_000 is five channels at MaxStreamsPerChannel, or five entries for every
	// observable stream -- far past any real configuration, while holding the
	// definitions record itself to well under a MiB.
	MaxTotalStreamEntries = 50_000
	// MaxChannelOptsBytes bounds one channel's opts blob. Opts are opaque JSON
	// decoded per report format, so nothing else constrains their length, and
	// they travel in the definitions record, the precursor and observations that
	// vote to add a channel.
	//
	// 16 KiB is roughly two orders of magnitude above the largest real opts (an
	// ABI plus expressions, a few hundred bytes).
	MaxChannelOptsBytes = 16 << 10
	// MaxTotalOptsBytes bounds the sum over the whole set, because
	// MaxChannelOptsBytes alone would still permit MaxOutcomeChannelDefinitionsLength
	// (2_000) channels times 16 KiB, or 32 MiB.
	//
	// 1 MiB is ~512 B per channel at the channel-count limit. A production DON
	// measured 304 KiB of opts over 705 live channels (431 B each, nearly all
	// ABI), so this leaves it room to more than double its channel count before
	// the budget binds -- the bound has to be above where real configurations
	// grow, or it refuses legitimate admissions rather than abuse.
	//
	// Worst case it still leaves the definitions record inside libocr's 2 MiB
	// per-key limit: 1 MiB of opts plus MaxTotalStreamEntries worth of stream
	// entries plus per-channel framing measures 1.31 MiB, 66% of the limit
	// (measured by TestLimits_ChannelStateWorstCaseFitsPerKeyLimit).
	MaxTotalOptsBytes = 1 << 20

	// MaxTotalCalculatedStreams bounds how many calculated streams the whole
	// definition set may declare. One expression produces one value, so this is
	// the expression count too.
	MaxTotalCalculatedStreams = MaxPersistedAggregates

	// MaxExpressionsPerChannel bounds how many expressions one channel's opts
	// may declare. 32 is an order of magnitude above the real shapes.
	MaxExpressionsPerChannel = 32
	// MaxExpressionBytes bounds the length of one expression. The opts caps
	// bound the blob that carries it, not the expression itself, and parsing is
	// what turns those bytes into work. 2 KiB is an order of magnitude above
	// real shapes while still leaving room for several expressions plus
	// the ABI inside MaxChannelOptsBytes.
	MaxExpressionBytes = 2 << 10
	// MaxExpressionNodes bounds the AST node count of one expression, which is
	// also what bounds recursion: parsing and the two AST walks are recursive,
	// so the node count is the frame count in the worst case. 512 is an order
	// of magnitude above real shapes
	MaxExpressionNodes = 512

	// Stream history limits.
	//
	// A history "pair" is a (streamID, aggregator) tuple: the identity of one
	// persisted window of past agreed values. The aggregator is part of the
	// identity because the same stream can be aggregated differently by
	// different channels, and appending both into one series would silently
	// interleave two unrelated value series. The stream value's field
	// (bid/ask/benchmark) is NOT part of the identity: one stored window serves
	// every field, because a whole stream value is stored per record and the
	// field is selected when the window is read.
	//
	// Measured sizes of a full 1024-record window, marshaled:
	//
	//	Decimal, small integers               19.7 KiB  (19.7 B/record)
	//	Decimal, 18-digit price               26.0 KiB  (26.0 B/record)
	//	Decimal, 38-digit                     37.0 KiB  (37.0 B/record)
	//	TimestampedStreamValue, 18-digit      42.0 KiB  (42.0 B/record)
	//	Quote, three 18-digit decimals        60.0 KiB  (60.0 B/record)

	// MaxHistoryRecordsPerPair bounds the depth of the persisted history window
	// for a single pair, and therefore the maximum depth any expression may
	// request. Note this is per pair, not per stream: a stream aggregated two
	// ways holds two windows of up to this depth each.
	MaxHistoryRecordsPerPair = 1024
	// MaxHistoryPairs bounds how many pairs may have history at once. Pairs
	// already holding a window come first, then new pairs, each ordered by
	// (streamID, aggregator), and those beyond the cap are denied history,
	// channels referencing them become unreportable rather than silently
	// getting a shortened window. A stream aggregated two ways consumes
	// two of these, not one.
	MaxHistoryPairs = 128
	// MaxHistoryTotalBytes bounds the history bytes rewritten per round. The
	// worst case is MaxHistoryPairs * MaxHistoryPairRoundBytes, held under this
	// bound at compile time, so admission enforces only the pair cap. The OCR3.1
	// per-round budget for modified keys plus values is 10 MiB and is shared
	// with channel definitions and the other key prefixes, so history is held
	// well below it.
	MaxHistoryTotalBytes = 4 << 20
	// MaxHistoryRecordsPerExpression bounds the total history depth a single
	// expression may request, summed over all of its History calls. Each
	// requested record is work the evaluator does every round, so without this
	// one expression could combine many legal per-pair depths into an
	// arbitrarily expensive evaluation.
	MaxHistoryRecordsPerExpression = 4 * MaxHistoryRecordsPerPair

	// MaxTWAPCallsPerExpression bounds how many TWAP calls a single expression
	// may make.
	//
	// History depth is not a bound on TWAP work. A TWAP call needs only a
	// depth-1 history window, so MaxHistoryRecordsPerExpression permits
	// thousands of calls in one expression, and each is free to request the
	// longest window allowed — up to that many one-second buckets interpolated
	// every round, per channel, on the consensus path.
	//
	// Capping the count rather than pricing each call by its window is
	// deliberate: the count is syntactic, so it holds for a configuration built
	// at runtime, which a window-based budget could only bound by inspecting
	// literals. It is the coarser limit — every call is charged its worst case —
	// and that is the right trade for a limit consensus depends on.
	//
	// Four allows the shapes that need more than one window (a cross rate, a
	// spread between two TWAPs) while holding the per-round ceiling to four
	// maximum-length windows. Consensus-relevant, like every limit here: every
	// oracle must reject the same expression, so it is never per-node
	// configurable.
	MaxTWAPCallsPerExpression = 4
	// MaxTotalTWAPCalls bounds the TWAP calls across the whole definition set.
	//
	// MaxTWAPCallsPerExpression bounds one expression, but expressions are
	// bounded only by MaxTotalCalculatedStreams and MaxTotalOptsBytes, which
	// between them admit thousands of maximum-length TWAP calls, all evaluated
	// every round on every oracle. Like the per-expression cap, this charges
	// every call its worst case.
	//
	// A call costs one multiplication per missing interior second plus one
	// logarithm and one exponential per interior gap, and the gap count is not
	// bounded by the acceptance rule. The worst case is a maximum-depth history
	// with a one-second gap between every pair of records. The realistic shape,
	// costs tens of microseconds per call. Like the other whole-set budgets,
	// admission and the channel vote merge enforce it, and a committed set over
	// it still verifies.
	MaxTotalTWAPCalls = 64
	// MaxHistoryRecordBytes is the maximum serialized size of one history
	// record, enforced on append (StreamHistory.Append) and on chunk decode. It
	// sizes MaxHistoryPairRoundBytes, so enforcing it is what makes the
	// per-round budget a real bound rather than an estimate.
	//
	// It has to be enforced rather than assumed because MaxDecimalExponent
	// bounds a decimal's exponent but not its coefficient length: a 1000-digit
	// coefficient is ~415 bytes, so an unchecked Quote of three of them would be
	// ~1.3 KB per record and a full window ~1.3 MB — orders of magnitude past
	// what the byte budget was sized for, and still under libocr's 2 MiB
	// per-key limit, so nothing else would reject it.
	//
	// 128 B is roughly twice the largest measured record (a quote of three
	// 18-digit decimals, 60 B), so it accommodates real feeds while rejecting
	// pathological values. A rejected record leaves a gap in the series, which
	// is honest, and is logged.
	MaxHistoryRecordBytes = 128

	// MaxHistoryChunkRecords is the number of records held by one slot of the
	// chunked ring layout. It is the single knob of that layout: per-round write
	// bytes are proportional to it, per-round reads are proportional to depth
	// divided by it, and both are comfortable at 64.
	//
	// For a quote stream (60 B/record) a full chunk is 3.9 KiB, so a pair costs
	// ~1.9 KiB of writes in an average round instead of rewriting the whole
	// window, and a 1024-deep window is read in 18 point reads instead of 1024.
	// The value is consensus-relevant — it determines the bytes every oracle
	// writes — so it is a constant here and never per-node configurable.
	// Changing it changes the stored layout and requires resetting every window.
	//
	// It must divide MaxHistoryRecordsPerPair, so that a window at maximum depth
	// is an exact number of chunks (asserted below at compile time).
	MaxHistoryChunkRecords = 64
	// MaxHistoryChunkSlots is the size of the ring: the number of distinct chunk
	// slots one pair may occupy.
	//
	// A window retains at most MaxHistoryRecordsPerPair/MaxHistoryChunkRecords+1
	// chunks — the +1 for the partially consumed oldest chunk — and a round may
	// hold one more transiently, between appending into a freshly created chunk
	// and evicting the oldest. Hence +2.
	//
	// The ring is deliberately a fixed, small, statically known slot space
	// rather than an unbounded sequence: the in-round reader offers no range
	// scan, so if a header is ever unreadable there is no way to discover which
	// chunk keys exist. A bounded slot space makes recovery a blind delete of
	// every slot. Reuse of a slot across a lap of the ring is caught by the
	// sequence stored inside each chunk.
	MaxHistoryChunkSlots = MaxHistoryRecordsPerPair/MaxHistoryChunkRecords + 2
	// The chunk size must divide the maximum depth, or the floor above
	// undersizes the ring by one slot. Fail compilation otherwise.
	_ = uint(0 - MaxHistoryRecordsPerPair%MaxHistoryChunkRecords)
	// MaxHistoryRetainedRecords is the most records a window may hold. Retention
	// works in whole chunks, so a window overshoots its required depth by up to
	// one chunk less one record. Readers ask for an exact depth and never see
	// the overshoot.
	MaxHistoryRetainedRecords = MaxHistoryRecordsPerPair + MaxHistoryChunkRecords - 1
	// MaxHistoryHeaderBytes bounds the serialized size of a window header: a
	// couple of scalars plus two arrays of at most MaxHistoryChunkSlots entries,
	// which lands under 300 B. 512 leaves headroom without mattering to the
	// budget it feeds.
	MaxHistoryHeaderBytes = 512
	// MaxHistoryPairRoundBytes is what one pair can cost the per-round byte
	// budget: the newest chunk, rewritten every round, plus the header. Sealed
	// chunks are immutable and evictions are deletes, so nothing else is
	// written however deep the window is.
	//
	// This is the number that makes the chunked layout worth having: it is
	// independent of the window depth, where the single-blob layout charged
	// requiredCount * MaxHistoryRecordBytes every round.
	MaxHistoryPairRoundBytes = MaxHistoryChunkRecords*MaxHistoryRecordBytes + MaxHistoryHeaderBytes
	// Admission enforces only MaxHistoryPairs, so every admitted pair at its
	// worst case must fit MaxHistoryTotalBytes. Fail compilation otherwise.
	_ = uint(MaxHistoryTotalBytes - MaxHistoryPairs*MaxHistoryPairRoundBytes)

	// MaxDecompressedObservationLength bounds the size of an observation after
	// zstd decompression.
	//
	// A legitimate observation is bounded by
	// MaxObservationStreamValuesLength stream values plus
	// MaxObservationUpdateChannelDefinitionsLength channel definitions of up
	// to MaxStreamsPerChannel streams each, which lands in the low single-digit
	// MiB range. 16 MiB leaves generous headroom.
	//
	// This bounds the v30 observation and the v31 stream-values blob. The
	// v31 observation itself is not compressed and is bounded by the libocr
	// observation limit instead (see the v31 PluginFactory).
	MaxDecompressedObservationLength = 16 << 20

	// MaxPersistedAggregates bounds how many (streamID, aggregator) pairs may
	// carry a timestamped aggregate forward across rounds in the v31 r/agg
	// record.
	MaxPersistedAggregates = 2 * MaxObservationStreamValuesLength

	// MaxHistoryBackfillObservations bounds the maximum number of
	// observations to backfill per definition.
	MaxHistoryBackfillObservations = 64

	// Stateful function limits.
	//
	// A stateful function (see llo/protocol/calculated) keeps opaque state
	// between rounds under a (function name, 32-byte key) pair named in the
	// expression. Every key's state lives in one replicated record that is
	// rewritten whenever any state changes, so these bound both what the record
	// can hold and what a round can cost.

	// MaxStatefulStateBytes bounds the state one key may hold. A function
	// returning more fails that round, and its previous state is kept. 256 B
	// leaves room for a handful of full-precision decimals and timestamps,
	// which is what a function advancing a value over time needs.
	MaxStatefulStateBytes = 256
	// MaxStatefulKeys bounds how many keys may hold state at once. Keys are
	// admitted in order of the lowest channel ID referencing them, then by
	// (name, key); keys past the cap are denied and the channels reading them
	// do not report, rather than one of them silently losing its state.
	MaxStatefulKeys = 128
	// MaxStatefulStateTotalBytes bounds the state of every key together, which
	// is what the record costs the per-round key-value budget when it is
	// rewritten. It is the product of the two limits above, so it holds by
	// construction and is enforced only as an internal consistency check.
	MaxStatefulStateTotalBytes = MaxStatefulKeys * MaxStatefulStateBytes
	// MaxStatefulCallsPerExpression bounds how many stateful function calls a
	// single expression may make. Each is a state read, an evaluation and
	// possibly a state write every round, so the count is capped syntactically,
	// as TWAP calls are. Two allows a value and its reference to be advanced
	// side by side.
	MaxStatefulCallsPerExpression = 2
	// MaxStatefulFunctionNameBytes bounds the name a stateful function is
	// registered under. Every key's entry in the replicated record carries it,
	// so it is part of what bounds the record's size.
	MaxStatefulFunctionNameBytes = 64
)
