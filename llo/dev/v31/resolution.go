package llo

import (
	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// intervalElapsed reports whether obsTsNs is at least minReportIntervalNs after
// validAfterNs, counted in whole ticks of res.
//
// Both timestamps are truncated with protocol.ConvertTimestamp, the same
// conversion the codecs apply when encoding. The interval rounds up to whole
// ticks and is at least one tick, so validAfterNs and obsTsNs never fall in the
// same tick, otherwise the encoded report would be not yet valid (ValidFrom
// after Timestamp).
//
// Counting in ticks keeps report times aligned to the format's ticks. Measured
// in continuous nanoseconds from the previous report, an interval equal to the
// tick lets each report land a round later within its tick until one tick has
// no report at all.
func intervalElapsed(validAfterNs, obsTsNs, minReportIntervalNs uint64, res protocol.TimeResolution) bool {
	if obsTsNs <= validAfterNs {
		return false
	}
	tick := tickNanoseconds(res)
	// Round up without adding, so an interval near MaxUint64 cannot wrap.
	ticks := minReportIntervalNs / tick
	if minReportIntervalNs%tick != 0 {
		ticks++
	}
	ticks = max(ticks, 1)
	return protocol.ConvertTimestamp(obsTsNs, res)-protocol.ConvertTimestamp(validAfterNs, res) >= ticks
}

// tickNanoseconds returns the length of one tick of res in nanoseconds. Unknown
// resolutions use 1, as protocol.ConvertTimestamp leaves them in nanoseconds.
func tickNanoseconds(res protocol.TimeResolution) uint64 {
	switch res {
	case protocol.ResolutionSeconds:
		return 1e9
	case protocol.ResolutionMilliseconds:
		return 1e6
	case protocol.ResolutionMicroseconds:
		return 1e3
	default:
		return 1
	}
}
