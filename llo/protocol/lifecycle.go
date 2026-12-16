package protocol

import (
	"fmt"
	"maps"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	ocr2types "github.com/smartcontractkit/libocr/offchainreporting2/types"
)

// Protocol instances start in either the staging or production stage. They
// may later be retired and "hand over" their work to another protocol instance
// that will move from the staging to the production stage.
//
// These lifecycle constants and the retirement handover types are shared
// across all LLO plugin versions.
const (
	LifeCycleStageStaging    llotypes.LifeCycleStage = "staging"
	LifeCycleStageProduction llotypes.LifeCycleStage = "production"
	LifeCycleStageRetired    llotypes.LifeCycleStage = "retired"
)

type RetirementReport struct {
	// Retirement reports are not guaranteed to be compatible across different
	// protocol versions
	ProtocolVersion uint32
	// Carries validity time stamps between protocol instances to ensure there
	// are no gaps
	ValidAfterNanoseconds map[llotypes.ChannelID]uint64
	// HistoryBackfill maps the channels of ValidAfterNanoseconds that were
	// history backfills, whose watermark is the last row emitted rather than
	// the end of a reported window, to the channel each backfilled. It is nil
	// when the report does not say: JSON reports, which v30 writes, predate it.
	HistoryBackfill map[llotypes.ChannelID]llotypes.ChannelID `json:"-"`
}

// SameContents reports whether r and o hand over the same watermarks and
// channel kinds.
func (r RetirementReport) SameContents(o RetirementReport) bool {
	return r.ProtocolVersion == o.ProtocolVersion &&
		maps.Equal(r.ValidAfterNanoseconds, o.ValidAfterNanoseconds) &&
		(r.HistoryBackfill == nil) == (o.HistoryBackfill == nil) &&
		maps.Equal(r.HistoryBackfill, o.HistoryBackfill)
}

// The predecessor protocol instance stores its attested retirement report in
// this cache (locally, offchain), so it can be fetched by the successor
// protocol instance.
//
// PredecessorRetirementReportCache is populated by the old protocol instance
// writing to it and the new protocol instance reading from it.
//
// The sketch envisions it being implemented as a single object that is shared
// between different protocol instances.
type PredecessorRetirementReportCache interface {
	// AttestedRetirementReport returns the attested retirement report for the
	// given config digest from the local cache.
	//
	// This should return nil and not error in the case of a missing attested
	// retirement report.
	AttestedRetirementReport(predecessorConfigDigest ocr2types.ConfigDigest) ([]byte, error)
	// CheckAttestedRetirementReport verifies that an attested retirement
	// report, which may have come from another node, is valid (signed) with
	// signers corresponding to the given config digest.
	//
	// The signer set is read from the local cache, which the config poller
	// fills asynchronously, so the verdict is node-local: a caller that must
	// reach the same verdict on every node should agree on the signer set
	// first and use VerifyAttestedRetirementReport instead.
	CheckAttestedRetirementReport(predecessorConfigDigest ocr2types.ConfigDigest, attestedRetirementReport []byte) (RetirementReport, error)
	// PredecessorConfig returns the predecessor's signer set and f from the
	// local cache. exists is false while the config poller has not stored the
	// config yet.
	//
	// The order of signers is significant: a signature in an attested
	// retirement report names its signer by index into this slice.
	PredecessorConfig(predecessorConfigDigest ocr2types.ConfigDigest) (signers [][]byte, f uint8, exists bool)
	// VerifyAttestedRetirementReport verifies an attested retirement report
	// against an explicitly supplied signer set, reading no local state. Given
	// the same arguments it returns the same result on every node, so callers
	// that have agreed on the signer set can use it inside a state transition.
	VerifyAttestedRetirementReport(predecessorConfigDigest ocr2types.ConfigDigest, signers [][]byte, f uint8, attestedRetirementReport []byte) (RetirementReport, error)
}

// MaxSupportedProtocolVersion is the highest LLO protocol version this build
// understands. It must match the highest version [OffchainConfig.Validate]
// accepts, or a validly configured instance can never promote.
const MaxSupportedProtocolVersion uint32 = 2

// CheckCompatible reports whether this retirement report, produced by a
// predecessor protocol instance, may be consumed by a successor running the
// given LLO protocol version.
//
// Retirement reports are deliberately agnostic to the *OCR* version: a v3.0
// (OCR3.0) instance and a v3.1 (OCR3.1) instance exchange the same bytes, signed
// with the same onchain keyring, so either can hand over to the other. They are
// NOT guaranteed to be compatible across LLO *protocol* versions: a future
// version may change the meaning of ValidAfterNanoseconds or add state a
// successor must honour. A successor that cannot interpret a report must refuse
// to promote rather than silently seed watermarks it has misread.
//
// Only the report's own contents and the successor's configured version are
// read, so every oracle reaches the same verdict for the same bytes.
func (r RetirementReport) CheckCompatible(successorProtocolVersion uint32) error {
	if r.ProtocolVersion > MaxSupportedProtocolVersion {
		return fmt.Errorf("predecessor retirement report has unsupported protocol version %d (max supported: %d)", r.ProtocolVersion, MaxSupportedProtocolVersion)
	}
	if successorProtocolVersion > MaxSupportedProtocolVersion {
		return fmt.Errorf("this instance has unsupported protocol version %d (max supported: %d)", successorProtocolVersion, MaxSupportedProtocolVersion)
	}
	return nil
}
