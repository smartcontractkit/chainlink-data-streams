package protocol

import (
	"errors"
	"fmt"
	"math"
	"time"

	"google.golang.org/protobuf/proto"
)

// MaxDefaultMinReportIntervalNanoseconds bounds the report cadence. The
// interval gates every channel, so a larger value stalls all reporting for its
// whole length. LLO v31 enforces it (see llo/dev/v31.NewReportingPlugin).
const MaxDefaultMinReportIntervalNanoseconds = uint64(5 * time.Second)

// SaturatingAdd returns a+b, clamped to MaxUint64 instead of wrapping.
//
// Use it for validAfter+DefaultMinReportIntervalNanoseconds. A wrapped sum is
// small, so the cadence comparison would always pass and the interval would
// silently stop gating anything. Clamping makes the gate fail closed.
func SaturatingAdd(a, b uint64) uint64 {
	if sum := a + b; sum >= a {
		return sum
	}
	return math.MaxUint64
}

type OffchainConfig struct {
	// AllowColumnarBlobs admits columnar v31 blobs once every oracle can read them.
	AllowColumnarBlobs bool
	ProtocolVersion    uint32
	// DefaultMinReportIntervalNanoseconds is the default minimum report interval in nanoseconds.
	// It must be set to 0 for protocol version 0.
	// It must be set to 1 or greater for protocol version 1+.
	//
	// NOTE: This merely controls the _minimum_ interval between reports. It
	// does not guarantee a maximum interval. If you want reports to be
	// produced quickly, you are still limited by OCR3's DeltaRound and
	// DeltaGrace params, as well as networking latency.
	DefaultMinReportIntervalNanoseconds uint64
	// EnableObservationCompression enables observation compression.
	EnableObservationCompression bool
	// AggregationFaultTolerance is how many Byzantine contributors per-stream
	// aggregation tolerates in LLO v31: it sets the contribution floor to
	// 2*AggregationFaultTolerance+1. nil means unset: LLO v30 ignores it, LLO
	// v3.1 refuses to construct a plugin.
	//
	// There is no default. The right value depends on the DON's observed
	// per-stream omission rate, so a default would either silently weaken
	// safety or silently stall reporting.
	//
	// LLO v31 bounds it to [1, F], or to 0 when F is 0. Values below F
	// tolerate fewer Byzantine contributors than consensus tolerates oracles.
	AggregationFaultTolerance *uint32
}

func DecodeOffchainConfig(b []byte) (o OffchainConfig, err error) {
	pbuf := &LLOOffchainConfigProto{}
	err = proto.Unmarshal(b, pbuf)
	if err != nil {
		// HACK: We have actual invalid bytes written on-chain, which we have
		// to handle to be compatible with older builds which ignored offchain
		// config.
		//
		// FIXME: Return error instead after v0 is fully decommissioned and all
		// contracts have been updated with proper v1 config.
		//
		// MERC-2272
		return o, nil
		// return o, fmt.Errorf("failed to decode offchain config: expected protobuf (got: 0x%x); %w", b, err)
	}
	o.AllowColumnarBlobs = pbuf.AllowColumnarBlobs
	o.ProtocolVersion = pbuf.ProtocolVersion
	o.DefaultMinReportIntervalNanoseconds = pbuf.DefaultMinReportIntervalNanoseconds
	o.EnableObservationCompression = pbuf.EnableObservationCompression
	o.AggregationFaultTolerance = pbuf.AggregationFaultTolerance
	// NOTE: Validate must run on the decoded values. A node that cannot honour the
	// configured version must refuse to run rather than diverge from the nodes
	// that can.
	if err := o.Validate(); err != nil {
		return o, fmt.Errorf("failed to decode offchain config: %w", err)
	}
	return
}

func (c OffchainConfig) Encode() ([]byte, error) {
	pbuf := &LLOOffchainConfigProto{
		AllowColumnarBlobs:                  c.AllowColumnarBlobs,
		ProtocolVersion:                     c.ProtocolVersion,
		DefaultMinReportIntervalNanoseconds: c.DefaultMinReportIntervalNanoseconds,
		EnableObservationCompression:        c.EnableObservationCompression,
		AggregationFaultTolerance:           c.AggregationFaultTolerance,
	}
	return proto.Marshal(pbuf)
}

func (c OffchainConfig) Validate() error {
	switch c.ProtocolVersion {
	case 0:
		if c.DefaultMinReportIntervalNanoseconds != 0 {
			return errors.New("default report cadence must be 0 if protocol version is 0")
		}
	case 1, 2:
		// Version 2 is version 1 with a channel vote hash that commits to every
		// field of the channel definition (see protocol.ChannelHashV2).
		// Nothing else differs, so the cadence rules are the same.
		//
		// A zero cadence is accepted. Validate on v30 used to run on the
		// zero-valued struct before the decoded fields were assigned, so
		// this rule never fired and groups were configured on-chain with
		// version 1 and a zero cadence. Those groups have been running with
		// the minimum-interval gate inert, but using the channels report
		// cadence. Rejecting the config now would stop every node in them.
		// Zero keeps meaning zero so that an upgraded node reports exactly
		// what its not-yet-upgraded peers report. Raising the cadence is a
		// config change, which lands atomically on a new config digest.
		// v31 Factory checks this strictly.
	default:
		return fmt.Errorf("unknown protocol version: %d", c.ProtocolVersion)
	}
	// AggregationFaultTolerance is validated where it is used: LLO v30 ignores
	// it, LLO v31 requires it (see llo/dev/v31.NewReportingPlugin). Nothing here
	// can tell which plugin will consume this config. The bound below only
	// keeps the int conversion and the 2x+1 arithmetic safe.
	if c.AggregationFaultTolerance != nil && *c.AggregationFaultTolerance > math.MaxInt8 {
		return fmt.Errorf("aggregationFaultTolerance out of range: %d", *c.AggregationFaultTolerance)
	}
	return nil
}
