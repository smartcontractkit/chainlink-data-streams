package pluginconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// Duration is a time.Duration that decodes from a duration string in both TOML
// and JSON, so the v31 knobs read as "2s" in a job spec.
type Duration time.Duration

func (d Duration) Duration() time.Duration { return time.Duration(d) }

func (d Duration) String() string { return time.Duration(d).String() }

func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

// UnmarshalJSON accepts a duration string ("2s") or a plain number of
// nanoseconds, matching time.Duration's own JSON encoding.
func (d *Duration) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		return d.UnmarshalText([]byte(s))
	}
	var n int64
	if err := json.Unmarshal(data, &n); err != nil {
		return fmt.Errorf("invalid duration: %s", string(data))
	}
	*d = Duration(n)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(strconv.Quote(time.Duration(d).String())), nil
}

// V31Config carries the v31 plugin knobs. Every field is optional: left at
// zero the plugin applies its own default. Only meaningful when PluginVersion
// is "v31".
type V31Config struct {
	// VerboseLogging enables additional, potentially expensive logging.
	VerboseLogging bool `json:"verboseLogging" toml:"verboseLogging"`

	// MaxDurationBlobObservation is the deadline the blob pump gives
	// DataSource.Observe. Zero uses the OCR MaxDurationObservation, as v30
	// does. OCR3.1 only uses MaxDurationObservation to log a warning, so set
	// this to decouple the data source deadline from it.
	MaxDurationBlobObservation Duration `json:"maxDurationBlobObservation" toml:"maxDurationBlobObservation"`

	// MaxDurationBlobBroadcast is the deadline of a blob pump cycle's
	// BroadcastBlob call. Zero uses 10s.
	MaxDurationBlobBroadcast Duration `json:"maxDurationBlobBroadcast" toml:"maxDurationBlobBroadcast"`

	// Plugin telemetry. Each is decided here for v31, independently of
	// the node CaptureEATelemetry parameter, which keeps driving data source telemetry.
	//
	// CaptureOutcomeTelemetry emits one outcome per StateTransition.
	CaptureOutcomeTelemetry bool `json:"captureOutcomeTelemetry" toml:"captureOutcomeTelemetry"`
	// CaptureReportTelemetry emits one telemetry per report.
	CaptureReportTelemetry bool `json:"captureReportTelemetry" toml:"captureReportTelemetry"`
	// CaptureAttributedObservationTelemetry emits the decoded oracle observations that made into
	// the state transition.
	CaptureAttributedObservationTelemetry bool `json:"captureAttributedObservationTelemetry" toml:"captureAttributedObservationTelemetry"`
	// CaptureStagingTelemetry makes a staging instance emit the plugin telemetry
	// enabled above. Off, only a production instance emits it.
	CaptureStagingTelemetry bool `json:"captureStagingTelemetry" toml:"captureStagingTelemetry"`
}

// IsZero reports whether no knob is set, so the caller can tell an absent block
// from one that configures defaults.
func (o V31Config) IsZero() bool {
	return o == V31Config{}
}

func (o V31Config) Validate() (merr error) {
	if o.MaxDurationBlobObservation < 0 {
		merr = errors.Join(merr, fmt.Errorf("llo: v31: MaxDurationBlobObservation must not be negative, got: %s", o.MaxDurationBlobObservation))
	}
	if o.MaxDurationBlobBroadcast < 0 {
		merr = errors.Join(merr, fmt.Errorf("llo: v31: MaxDurationBlobBroadcast must not be negative, got: %s", o.MaxDurationBlobBroadcast))
	}
	return merr
}
