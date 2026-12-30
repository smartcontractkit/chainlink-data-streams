package protocol

import (
	"fmt"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

// MerkleFamily returns the signing family that channels in format join under
// SigningSchemeMerkle, and false if format has none.
//
// The EVM family covers every format with a codec in llo/reportcodec/evm. They
// all produce reports for EVM verifiers and hash with keccak256, so one bundle
// can hold all of them. An EVMStreamlined channel joins only with a feed ID, so
// its reports start with one like the others (see ReportCodecEVMStreamlined).
func MerkleFamily(format llotypes.ReportFormat) (llotypes.ReportFormat, bool) {
	switch format {
	case llotypes.ReportFormatEVMPremiumLegacy,
		llotypes.ReportFormatEVMABIEncodeUnpacked,
		llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
		llotypes.ReportFormatEVMStreamlined:
		return llotypes.ReportFormatEVMMerkle, true
	default:
		return 0, false
	}
}

// IsMerkleFamily reports whether format is a signing family.
func IsMerkleFamily(format llotypes.ReportFormat) bool {
	return format == llotypes.ReportFormatEVMMerkle
}

// SigningFamily returns how the reports of a channel defined by cd are signed:
// the family they join as Merkle leaves and true, or false when each report is
// signed on its own. It fails for an unknown scheme, or SigningSchemeMerkle on
// a format with no signing family.
func SigningFamily(cd llotypes.ChannelDefinition) (llotypes.ReportFormat, bool, error) {
	switch cd.SigningScheme {
	case llotypes.SigningSchemeDefault:
		return 0, false, nil
	case llotypes.SigningSchemeMerkle:
		family, ok := MerkleFamily(cd.ReportFormat)
		if !ok {
			return 0, false, fmt.Errorf("signing scheme %q is not supported for report format %s", cd.SigningScheme, cd.ReportFormat)
		}
		return family, true, nil
	default:
		return 0, false, fmt.Errorf("unknown signing scheme %.32q", cd.SigningScheme)
	}
}

// VerifySigningScheme checks how a channel definition is signed. A signing
// family is never a channel format, and SigningFamily must accept the scheme.
func VerifySigningScheme(cd llotypes.ChannelDefinition) error {
	if IsMerkleFamily(cd.ReportFormat) {
		return fmt.Errorf("report format %s is a signing family, not a channel format", cd.ReportFormat)
	}
	_, _, err := SigningFamily(cd)
	return err
}
