package protocol

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

// testAgreedNanoseconds is the agreed observation timestamp the admission
// tests run at, later than every backfill row they install.
const testAgreedNanoseconds uint64 = 2_000_000_000 * uint64(time.Second)

func Test_ObservationTimestampKeyToNanoseconds_Overflow(t *testing.T) {
	// Scaling wraps, and it wraps in the dangerous direction: callers compare
	// the result against an upper bound it must be below, so a wrapped
	// far-future key would read as a valid past timestamp.
	for _, tc := range []struct {
		name   string
		rawKey uint64
		res    TimeResolution
		want   uint64
		wantOK bool
	}{
		{"seconds", 1_700_000_000, ResolutionSeconds, uint64(1_700_000_000) * uint64(1e9), true},
		{"largest representable second", math.MaxUint64 / uint64(1e9), ResolutionSeconds, (math.MaxUint64 / uint64(1e9)) * 1e9, true},
		{"seconds overflow", math.MaxUint64/uint64(1e9) + 1, ResolutionSeconds, 0, false},
		{"milliseconds overflow", math.MaxUint64/uint64(1e6) + 1, ResolutionMilliseconds, 0, false},
		{"microseconds overflow", math.MaxUint64/uint64(1e3) + 1, ResolutionMicroseconds, 0, false},
		{"nanoseconds never overflow", math.MaxUint64, ResolutionNanoseconds, math.MaxUint64, true},
		{"unknown resolution is rejected", 1, TimeResolution(200), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ObservationTimestampKeyToNanoseconds(tc.rawKey, tc.res)
			require.Equal(t, tc.wantOK, ok)
			require.Equal(t, tc.want, got)
		})
	}

	// The wrapped value is what makes this worth guarding: it is far below any
	// plausible reference time, so every "must be in the past" check it is fed
	// to would pass. Computed through variables because the constant expression
	// does not compile.
	rawKey, multiplier := math.MaxUint64/uint64(1e9)+1, uint64(1e9)
	require.Less(t, rawKey*multiplier, uint64(1_700_000_000)*multiplier)
}

func Test_TargetChannelTimeResolution_CoversEveryReportFormat(t *testing.T) {
	// A new report format must be mapped on purpose: guessing its resolution
	// would publish backfill reports with the wrong validAfter window.
	for _, rf := range llotypes.ReportFormats {
		t.Run(rf.String(), func(t *testing.T) {
			target := llotypes.ChannelDefinition{ReportFormat: rf}
			_, err := TargetChannelTimeResolution(target)
			require.NoError(t, err)
			_, err = ReportTimestampResolutionNanos(target)
			require.NoError(t, err)
		})
	}

	_, err := TargetChannelTimeResolution(llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormat(1000)})
	require.ErrorContains(t, err, "unsupported history_backfill target report format")
	_, err = ReportTimestampResolutionNanos(llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormat(1000)})
	require.ErrorContains(t, err, "unsupported history_backfill target report format")
}

func Test_ReportTimestampResolutionNanos(t *testing.T) {
	for _, tc := range []struct {
		name string
		cd   llotypes.ChannelDefinition
		want uint64
	}{
		{"premium legacy", llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatEVMPremiumLegacy}, 1e9},
		{"json", llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatJSON}, 1e9},
		{"abi without opts", llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked}, 1e9},
		{"abi seconds", llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked, Opts: []byte(`{"TimeResolution":"s"}`)}, 1e9},
		{"abi milliseconds", llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked, Opts: []byte(`{"TimeResolution":"ms"}`)}, 1e6},
		{"abi microseconds", llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpacked, Opts: []byte(`{"TimeResolution":"us"}`)}, 1e3},
		{"abi expr nanoseconds", llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatEVMABIEncodeUnpackedExpr, Opts: []byte(`{"TimeResolution":"ns"}`)}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReportTimestampResolutionNanos(tc.cd)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func Test_GetHistoryBackfillOpts(t *testing.T) {
	raw := llotypes.ChannelOpts(`{"targetChannelId":7,"observations":{"1700000000":{"1":"1.5"}}}`)
	cd := llotypes.ChannelDefinition{ReportFormat: llotypes.ReportFormatHistoryBackfill, Opts: raw}

	want, err := ParseHistoryBackfillOpts(raw)
	require.NoError(t, err)

	t.Run("no cache parses the definition", func(t *testing.T) {
		got, err := GetHistoryBackfillOpts(nil, cd, 1)
		require.NoError(t, err)
		require.Equal(t, want, got)
	})
	t.Run("cache returns the same opts", func(t *testing.T) {
		c := NewOptsCache()
		c.Set(1, raw)
		got, err := GetHistoryBackfillOpts(c, cd, 1)
		require.NoError(t, err)
		require.Equal(t, want, got)

		// Served from the decoded entry the second time; same value.
		got, err = GetHistoryBackfillOpts(c, cd, 1)
		require.NoError(t, err)
		require.Equal(t, want, got)
	})
	t.Run("a channel missing from the cache falls back to the definition", func(t *testing.T) {
		got, err := GetHistoryBackfillOpts(NewOptsCache(), cd, 1)
		require.NoError(t, err)
		require.Equal(t, want, got)
	})
	t.Run("empty opts are rejected even though they decode", func(t *testing.T) {
		// GetOpts skips the unmarshal for empty raw bytes and yields the zero
		// value without error, which the post-decode rules have to catch.
		c := NewOptsCache()
		c.Set(2, nil)
		_, err := GetHistoryBackfillOpts(c, llotypes.ChannelDefinition{}, 2)
		require.Error(t, err)
	})
}

func Test_ValidateHistoryBackfillTarget(t *testing.T) {
	backfill := func(targetID llotypes.ChannelID) llotypes.ChannelDefinition {
		return llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatHistoryBackfill,
			Streams:      []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}},
			Opts:         llotypes.ChannelOpts(fmt.Sprintf(`{"targetChannelId":%d,"observations":{"1700000000":{"1":"1.5"}}}`, targetID)),
		}
	}
	reportable := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatEVMPremiumLegacy,
		Streams:      []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}},
	}

	t.Run("a reportable target is accepted", func(t *testing.T) {
		defs := llotypes.ChannelDefinitions{1: backfill(2), 2: reportable}
		require.NoError(t, ValidateHistoryBackfillTarget(defs[1], defs))
	})
	t.Run("targeting itself is rejected", func(t *testing.T) {
		defs := llotypes.ChannelDefinitions{1: backfill(1)}
		require.ErrorContains(t, ValidateHistoryBackfillTarget(defs[1], defs),
			"is itself a history_backfill channel")
	})
	t.Run("targeting another backfill channel is rejected", func(t *testing.T) {
		defs := llotypes.ChannelDefinitions{1: backfill(2), 2: backfill(3), 3: reportable}
		require.ErrorContains(t, ValidateHistoryBackfillTarget(defs[1], defs),
			"is itself a history_backfill channel")
	})

	// The rule is admission-only: a committed self-targeting channel must not
	// stop an oracle from observing, but it must not be installable either.
	t.Run("committed definitions keep working", func(t *testing.T) {
		defs := llotypes.ChannelDefinitions{1: backfill(1)}
		codecs := map[llotypes.ReportFormat]ReportCodec{}
		require.NoError(t, VerifyChannelDefinitions(codecs, defs))
		err := VerifyChannelDefinitionsForAdmission(codecs, defs, map[llotypes.ChannelID]struct{}{1: {}}, testAgreedNanoseconds)
		require.ErrorContains(t, err, "is itself a history_backfill channel")
	})

	// Turning a committed backfill channel target into a backfill channel
	// leaves the backfill channel own definition unchanged, so only the
	// target is being admitted.
	t.Run("admitting only the target is rejected", func(t *testing.T) {
		defs := llotypes.ChannelDefinitions{1: backfill(2), 2: backfill(3), 3: reportable}
		codecs := map[llotypes.ReportFormat]ReportCodec{}
		err := VerifyChannelDefinitionsForAdmission(codecs, defs, map[llotypes.ChannelID]struct{}{2: {}}, testAgreedNanoseconds)
		require.ErrorContains(t, err, "invalid history backfill channel 1: target channel 2 is itself a history_backfill channel")
	})
}

func Test_ValidateHistoryBackfillValues(t *testing.T) {
	backfill := func(agg llotypes.Aggregator, value string) llotypes.ChannelDefinition {
		return llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatHistoryBackfill,
			Streams:      []llotypes.Stream{{StreamID: 1, Aggregator: agg}},
			Opts:         llotypes.ChannelOpts(fmt.Sprintf(`{"targetChannelId":2,"observations":{"1700000000":{"1":%q}}}`, value)),
		}
	}
	target := func(agg llotypes.Aggregator) llotypes.ChannelDefinition {
		return llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatEVMPremiumLegacy,
			Streams:      []llotypes.Stream{{StreamID: 1, Aggregator: agg}},
		}
	}
	// 59 nines is 196 bits, one digit past what MaxDecimalCoefficientBits admits.
	oversized := strings.Repeat("9", 59)

	for _, tc := range []struct {
		name    string
		agg     llotypes.Aggregator
		value   string
		wantErr string
	}{
		{"a decimal is accepted", llotypes.AggregatorMedian, "1.5", ""},
		{"a valid quote is accepted", llotypes.AggregatorQuote, "Q{Bid: 1, Benchmark: 2, Ask: 3}", ""},
		{"an unparseable decimal is rejected", llotypes.AggregatorMedian, "not a number", "timestamp 1700000000: stream 1:"},
		{"an oversized decimal coefficient is rejected", llotypes.AggregatorMedian, oversized, ErrDecimalCoefficientOutOfRange.Error()},
		{"an oversized quote coefficient is rejected", llotypes.AggregatorQuote, fmt.Sprintf("Q{Bid: 1, Benchmark: 2, Ask: %s}", oversized), ErrDecimalCoefficientOutOfRange.Error()},
		{"an inverted quote is rejected", llotypes.AggregatorQuote, "Q{Bid: 3, Benchmark: 2, Ask: 1}", "quote violates bid <= benchmark <= ask"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defs := llotypes.ChannelDefinitions{1: backfill(tc.agg, tc.value), 2: target(tc.agg)}
			err := ValidateHistoryBackfillValues(defs[1], defs)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Run("a missing target is left to ValidateHistoryBackfillAgainstDefinitions", func(t *testing.T) {
		defs := llotypes.ChannelDefinitions{1: backfill(llotypes.AggregatorMedian, "not a number")}
		require.NoError(t, ValidateHistoryBackfillValues(defs[1], defs))
	})

	// The rule is admission-only: committed rows are left to the runtime path,
	// but no new one is installable.
	t.Run("committed definitions keep working", func(t *testing.T) {
		defs := llotypes.ChannelDefinitions{1: backfill(llotypes.AggregatorQuote, "Q{Bid: 3, Benchmark: 2, Ask: 1}"), 2: target(llotypes.AggregatorQuote)}
		codecs := map[llotypes.ReportFormat]ReportCodec{}
		require.NoError(t, VerifyChannelDefinitions(codecs, defs))
		err := VerifyChannelDefinitionsForAdmission(codecs, defs, map[llotypes.ChannelID]struct{}{1: {}}, testAgreedNanoseconds)
		require.ErrorContains(t, err, "quote violates bid <= benchmark <= ask")
	})
}

func Test_ValidateHistoryBackfillInPast(t *testing.T) {
	backfill := func(keys ...uint64) llotypes.ChannelDefinition {
		rows := make([]string, 0, len(keys))
		for _, k := range keys {
			rows = append(rows, fmt.Sprintf(`"%d":{"1":"1"}`, k))
		}
		return llotypes.ChannelDefinition{
			ReportFormat: llotypes.ReportFormatHistoryBackfill,
			Streams:      []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}},
			Opts:         llotypes.ChannelOpts(fmt.Sprintf(`{"targetChannelId":2,"observations":{%s}}`, strings.Join(rows, ","))),
		}
	}
	target := llotypes.ChannelDefinition{
		ReportFormat: llotypes.ReportFormatEVMPremiumLegacy,
		Streams:      []llotypes.Stream{{StreamID: 1, Aggregator: llotypes.AggregatorMedian}},
	}
	// Keys of an EVMPremiumLegacy target are seconds.
	const agreedSeconds = 1_700_000_000
	agreed := uint64(agreedSeconds) * uint64(time.Second)

	for _, tc := range []struct {
		name    string
		keys    []uint64
		agreed  uint64
		wantErr string
	}{
		{"rows before the agreed timestamp are accepted", []uint64{agreedSeconds - 2, agreedSeconds - 1}, agreed, ""},
		{"a row at the agreed timestamp is rejected", []uint64{agreedSeconds - 1, agreedSeconds}, agreed, "raw 1700000000) is not before the agreed observation timestamp"},
		{"a row after the agreed timestamp is rejected", []uint64{agreedSeconds - 1, agreedSeconds + 3600}, agreed, "raw 1700003600) is not before the agreed observation timestamp"},
		{"the earliest future row is reported", []uint64{agreedSeconds + 2, agreedSeconds + 1}, agreed, "raw 1700000001)"},
		{"every row is rejected before any time is agreed", []uint64{1}, 0, "raw 1) is not before the agreed observation timestamp 0"},
		{"an unrepresentable key is left to the baseline", []uint64{math.MaxUint64}, agreed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defs := llotypes.ChannelDefinitions{1: backfill(tc.keys...), 2: target}
			err := ValidateHistoryBackfillInPast(defs[1], defs, tc.agreed)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Run("a missing target is left to ValidateHistoryBackfillAgainstDefinitions", func(t *testing.T) {
		defs := llotypes.ChannelDefinitions{1: backfill(agreedSeconds + 1)}
		require.NoError(t, ValidateHistoryBackfillInPast(defs[1], defs, agreed))
	})

	// The rule is admission-only: a committed future row is left to selection,
	// which emits it once its time comes, but no new one is installable.
	t.Run("committed definitions keep working", func(t *testing.T) {
		defs := llotypes.ChannelDefinitions{1: backfill(agreedSeconds + 1), 2: target}
		codecs := map[llotypes.ReportFormat]ReportCodec{}
		require.NoError(t, VerifyChannelDefinitions(codecs, defs))
		require.NoError(t, VerifyChannelDefinitionsForAdmission(codecs, defs, map[llotypes.ChannelID]struct{}{2: {}}, agreed))
		err := VerifyChannelDefinitionsForAdmission(codecs, defs, map[llotypes.ChannelID]struct{}{1: {}}, agreed)
		require.ErrorContains(t, err, "invalid history backfill channel 1: observation timestamp")

		ids, err := InadmissibleChannelIDsWithCache(codecs, defs, map[llotypes.ChannelID]struct{}{1: {}, 2: {}}, agreed, nil)
		require.NoError(t, err)
		require.Equal(t, map[llotypes.ChannelID]struct{}{1: {}}, ids)
	})
}
