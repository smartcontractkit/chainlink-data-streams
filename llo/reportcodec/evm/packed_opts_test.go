package evm

import (
	"testing"

	"github.com/stretchr/testify/require"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// The codec must read canonical opts (see protocol.CanonicalOpts) as it reads
// the opts they came from: v31 stores and votes for the canonical form.
func TestReportFormatEVMABIEncodeOpts_ReadsCanonicalOpts(t *testing.T) {
	for _, opts := range []string{
		`{"baseUSDFee":"0.32","expirationWindow":2592000,"feedID":"0x0003f4b3c5ae8a2cdd1b3bd0d6bc6d6b1a3a5e6d2c6b4b5a1e2d3c4b5a6978f1","abi":[{"type":"int192","multiplier":"1000000000000000000"}]}`,
		`{ "abi": [ {"type": "int192"}, {"type": "bool", "expression": "Sum(s1)", "expressionStreamId": 7} ], "feedID": "0x0000000000000000000000000000000000000000000000000000000000000001", "expirationWindow": 1, "baseUSDFee": "1.50", "TimeResolution": "ms", "maxReportRange": "10m" }`,
	} {
		_, ok := protocol.PackOpts(llotypes.ReportFormatEVMABIEncodeUnpacked, []byte(opts))
		require.True(t, ok)
		canonical := protocol.CanonicalOpts(llotypes.ReportFormatEVMABIEncodeUnpacked, []byte(opts))

		var want, got ReportFormatEVMABIEncodeOpts
		require.NoError(t, want.Decode([]byte(opts)))
		require.NoError(t, got.Decode(canonical))
		wantJSON, err := want.Encode()
		require.NoError(t, err)
		gotJSON, err := got.Encode()
		require.NoError(t, err)
		require.JSONEq(t, string(wantJSON), string(gotJSON))
	}
}
