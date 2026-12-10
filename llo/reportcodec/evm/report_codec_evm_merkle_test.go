package evm

import (
	"crypto/ecdsa"
	"encoding/binary"
	"fmt"
	"math/bits"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/libocr/commontypes"
	ocr2types "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
	"github.com/smartcontractkit/chainlink-data-streams/rpc"
)

// Test_ReportCodecEVMMerkle_Pack checks a packed report the way an onchain
// verifier would: rebuild the leaf from the payload, hash it up to the root
// with the proof, and recover the signers from the signed message.
func Test_ReportCodecEVMMerkle_Pack(t *testing.T) {
	digest := ocr2types.ConfigDigest{0x00, 0x09, 0xaa}
	seqNr := uint64(42)
	bundle := &protocol.LLOMerkleBundleProto{
		Family: uint32(llotypes.ReportFormatEVMMerkle),
		Leaves: []*protocol.LLOMerkleLeafProto{
			{ChannelID: 1, ReportFormat: uint32(llotypes.ReportFormatEVMPremiumLegacy), Report: []byte{0x01}},
			{ChannelID: 2, ReportFormat: uint32(llotypes.ReportFormatEVMABIEncodeUnpacked), Report: []byte{0x02, 0x02}},
			{ChannelID: 7, ReportFormat: uint32(llotypes.ReportFormatEVMABIEncodeUnpackedExpr), Report: []byte{0x07}},
			{ChannelID: 9, ReportFormat: uint32(llotypes.ReportFormatEVMStreamlined), Report: []byte{}},
			{ChannelID: 10, ReportFormat: uint32(llotypes.ReportFormatEVMABIEncodeUnpacked), Report: []byte("ten")},
		},
	}
	root, err := protocol.MerkleBundleRoot(bundle)
	require.NoError(t, err)
	msg := protocol.MerkleSigningMessage(digest, seqNr, llotypes.ReportFormatEVMMerkle, uint32(len(bundle.Leaves)), root)

	keys := make([]*ecdsa.PrivateKey, 2)
	sigs := make([]ocr2types.AttributedOnchainSignature, len(keys))
	for i := range keys {
		keys[i], err = crypto.GenerateKey()
		require.NoError(t, err)
		sigs[i].Signature, err = crypto.Sign(msg[:], keys[i])
		require.NoError(t, err)
		sigs[i].Signer = commontypes.OracleID(i) //nolint:gosec // test
	}

	reports, err := protocol.ExpandMerkleBundle(bundle)
	require.NoError(t, err)
	for i, d := range reports {
		report, err := protocol.EncodeMerkleReport(d)
		require.NoError(t, err)
		payload, err := ReportCodecEVMMerkle{}.Pack(digest, seqNr, report, sigs)
		require.NoError(t, err)

		values, err := MerklePayloadTypes.Unpack(payload)
		require.NoError(t, err)
		require.Len(t, values, 10)
		reportCtx := values[0].([3][32]byte)
		leaf := &protocol.LLOMerkleLeafProto{ChannelID: values[7].(uint32), ReportFormat: values[8].(uint32), Report: values[1].([]byte)}
		rs := values[2].([][32]byte)
		ss := values[3].([][32]byte)
		vs := values[4].([32]byte)
		leafCount := values[5].(uint32)
		leafIndex := values[6].(uint32)
		proof := values[9].([][32]byte)

		gotDigest := reportCtx[0]
		require.Equal(t, []byte(MerkleReportContextTag), reportCtx[1][:len(MerkleReportContextTag)])
		gotSeqNr := binary.BigEndian.Uint64(reportCtx[1][24:])
		assert.Equal(t, [32]byte{}, reportCtx[2])

		assert.Equal(t, [32]byte(digest), gotDigest)
		assert.Equal(t, seqNr, gotSeqNr)
		assert.Equal(t, uint32(i), leafIndex) //nolint:gosec // test
		assert.Equal(t, bundle.Leaves[i].Report, leaf.Report)

		proofBytes := make([][]byte, len(proof))
		for j := range proof {
			proofBytes[j] = proof[j][:]
		}
		gotRoot, err := protocol.MerkleRootFromProof(protocol.MerkleLeafHash(llotypes.ReportFormatEVMMerkle, leaf), leafIndex, leafCount, proofBytes)
		require.NoError(t, err)
		require.Equal(t, root, gotRoot)

		gotMsg := protocol.MerkleSigningMessage(ocr2types.ConfigDigest(gotDigest), gotSeqNr, llotypes.ReportFormatEVMMerkle, leafCount, gotRoot)
		require.Len(t, rs, len(keys))
		for j := range rs {
			sig := append(append(append([]byte{}, rs[j][:]...), ss[j][:]...), vs[j])
			pub, err := crypto.SigToPub(gotMsg[:], sig)
			require.NoError(t, err)
			assert.Equal(t, crypto.PubkeyToAddress(keys[j].PublicKey), crypto.PubkeyToAddress(*pub))
		}
	}

	// The fee manager and verifier proxy read a Merkle payload as a legacy
	// one, and a verifier without Merkle support rejects it.
	t.Run("decodes as a legacy payload and fails legacy verification", func(t *testing.T) {
		report, err := protocol.EncodeMerkleReport(reports[1])
		require.NoError(t, err)
		payload, err := ReportCodecEVMMerkle{}.Pack(digest, seqNr, report, sigs)
		require.NoError(t, err)

		values, err := PayloadTypes.Unpack(payload)
		require.NoError(t, err)
		reportCtx := values[0].([3][32]byte)
		reportData := values[1].([]byte)
		assert.Equal(t, [32]byte(digest), [32]byte(payload[:32]))
		assert.Equal(t, bundle.Leaves[1].Report, reportData)

		// A legacy report context has 27 zero bytes before epoch and round.
		assert.NotEqual(t, make([]byte, 27), reportCtx[1][:27])

		rs, ss, vs := values[2].([][32]byte), values[3].([][32]byte), values[4].([32]byte)
		legacyHash := crypto.Keccak256(crypto.Keccak256(reportData), reportCtx[0][:], reportCtx[1][:], reportCtx[2][:])
		for j := range rs {
			sig := append(append(append([]byte{}, rs[j][:]...), ss[j][:]...), vs[j])
			pub, err := crypto.SigToPub(legacyHash, sig)
			require.NoError(t, err)
			assert.NotEqual(t, crypto.PubkeyToAddress(keys[j].PublicKey), crypto.PubkeyToAddress(*pub))
		}
	})

	// The byte layout is the spec the onchain verifier is written against.
	t.Run("byte layout", func(t *testing.T) {
		d := reports[1]
		report, err := protocol.EncodeMerkleReport(d)
		require.NoError(t, err)
		payload, err := ReportCodecEVMMerkle{}.Pack(digest, seqNr, report, sigs)
		require.NoError(t, err)

		word := func(offset int) []byte { return payload[offset : offset+32] }
		uint64At := func(offset int) uint64 { return binary.BigEndian.Uint64(word(offset)[24:]) }

		n, p, l := len(sigs), len(d.Proof), len(d.Leaf.Report)
		reportOffset := 384
		rsOffset := reportOffset + 32 + (l+31)/32*32
		ssOffset := rsOffset + 32 + 32*n
		proofOffset := ssOffset + 32 + 32*n
		require.Len(t, payload, proofOffset+32+32*p)

		assert.Equal(t, digest[:], word(0))
		assert.Equal(t, []byte(MerkleReportContextTag), word(32)[:len(MerkleReportContextTag)])
		assert.Equal(t, make([]byte, 24-len(MerkleReportContextTag)), word(32)[len(MerkleReportContextTag):24])
		assert.Equal(t, seqNr, uint64At(32))
		assert.Equal(t, make([]byte, 32), word(64))
		assert.Equal(t, uint64(reportOffset), uint64At(96))
		assert.Equal(t, uint64(rsOffset), uint64At(128))
		assert.Equal(t, uint64(ssOffset), uint64At(160))
		for i, sig := range sigs {
			assert.Equal(t, sig.Signature[64], word(192)[i])
		}
		assert.Equal(t, make([]byte, 32-n), word(192)[n:])
		assert.Equal(t, uint64(d.LeafCount), uint64At(224))
		assert.Equal(t, uint64(d.LeafIndex), uint64At(256))
		assert.Equal(t, uint64(d.Leaf.ChannelID), uint64At(288))
		assert.Equal(t, uint64(d.Leaf.ReportFormat), uint64At(320))
		assert.Equal(t, uint64(proofOffset), uint64At(352))

		assert.Equal(t, uint64(l), uint64At(reportOffset))
		assert.Equal(t, d.Leaf.Report, payload[reportOffset+32:reportOffset+32+l])
		assert.Equal(t, uint64(n), uint64At(rsOffset))
		assert.Equal(t, uint64(n), uint64At(ssOffset))
		for i, sig := range sigs {
			assert.Equal(t, sig.Signature[:32], word(rsOffset+32+32*i))
			assert.Equal(t, sig.Signature[32:64], word(ssOffset+32+32*i))
		}
		assert.Equal(t, uint64(p), uint64At(proofOffset))
		for i, h := range d.Proof {
			assert.Equal(t, h, word(proofOffset+32+32*i))
		}
	})

	t.Run("rejects an invalid report", func(t *testing.T) {
		_, err := ReportCodecEVMMerkle{}.Pack(digest, seqNr, []byte{0xff}, sigs)
		require.Error(t, err)
	})
}

// Test_ReportCodecEVMMerkle_PayloadSizeVsLegacy measures how much larger a v3
// report is in transmission when it is signed as a Merkle leaf rather than on
// its own. The report bytes and signatures are the same in both.
//
// The ABI payload adds leafCount, leafIndex, channelId and reportFormat as four
// words, plus the proof as an offset, a length and one word per sibling. The
// TransmitRequest sent to the data engine wraps the payload with the same
// overhead for both. The transmit queue row stores the encoded Merkle report,
// leaf and proof, in place of the bare v3 report.
func Test_ReportCodecEVMMerkle_PayloadSizeVsLegacy(t *testing.T) {
	digest := ocr2types.ConfigDigest{0x00, 0x09, 0xaa}
	seqNr := uint64(42)
	const donID = 100002
	const numSigs = 6

	report := newValidPremiumLegacyReport()
	feedID := [32]byte{0x00, 0x03, 0x01}
	cd := llotypes.ChannelDefinition{Opts: llotypes.ChannelOpts(fmt.Sprintf(`{"baseUSDFee":"10.50","expirationWindow":60,"feedId":"0x%x","multiplier":10}`, feedID))}
	cache := protocol.NewOptsCache()
	cache.Set(report.ChannelID, cd.Opts)
	legacyCodec := NewReportCodecPremiumLegacy(logger.Test(t), donID)
	v3Report, err := legacyCodec.Encode(report, cd, cache)
	require.NoError(t, err)

	sigs := make([]ocr2types.AttributedOnchainSignature, numSigs)
	for i := range sigs {
		sig := make([]byte, 65)
		sig[0], sig[64] = byte(i+1), 27 //nolint:gosec // test

		sigs[i] = ocr2types.AttributedOnchainSignature{Signature: sig, Signer: commontypes.OracleID(i)} //nolint:gosec // test
	}

	wireSize := func(format llotypes.ReportFormat, payload []byte) int {
		b, err := proto.Marshal(&rpc.TransmitRequest{Payload: payload, ReportFormat: uint32(format)})
		require.NoError(t, err)
		return len(b)
	}
	pct := func(diff, base int) float64 { return 100 * float64(diff) / float64(base) }

	legacyPayload, err := legacyCodec.Pack(digest, seqNr, v3Report, sigs)
	require.NoError(t, err)
	legacyWire := wireSize(llotypes.ReportFormatEVMPremiumLegacy, legacyPayload)
	t.Logf("legacy: %d signatures, stored report %d bytes, payload %d bytes, TransmitRequest %d bytes", numSigs, len(v3Report), len(legacyPayload), legacyWire)

	for _, leafCount := range []int{1, 2, 3, 16, 100, 1000, 4096, protocol.MaxMerkleBundleLeaves} {
		t.Run(fmt.Sprintf("leaves=%d", leafCount), func(t *testing.T) {
			bundle := &protocol.LLOMerkleBundleProto{Family: uint32(llotypes.ReportFormatEVMMerkle)}
			for i := range leafCount {
				bundle.Leaves = append(bundle.Leaves, &protocol.LLOMerkleLeafProto{
					ChannelID:    uint32(i + 1), //nolint:gosec // test
					ReportFormat: uint32(llotypes.ReportFormatEVMPremiumLegacy),
					Report:       v3Report,
				})
			}
			reports, err := protocol.ExpandMerkleBundle(bundle)
			require.NoError(t, err)

			// Leaf 0 has a sibling at every level, so its proof is the longest.
			depth := bits.Len32(uint32(leafCount - 1)) //nolint:gosec // test
			require.Len(t, reports[0].Proof, depth)

			encoded, err := protocol.EncodeMerkleReport(reports[0])
			require.NoError(t, err)
			merklePayload, err := ReportCodecEVMMerkle{}.Pack(digest, seqNr, encoded, sigs)
			require.NoError(t, err)

			payloadDiff := len(merklePayload) - len(legacyPayload)
			assert.Equal(t, 4*32+2*32+32*depth, payloadDiff)

			merkleWire := wireSize(llotypes.ReportFormatEVMMerkle, merklePayload)
			wireDiff := merkleWire - legacyWire
			assert.Equal(t, payloadDiff, wireDiff)

			// Each proof hash costs a tag, a length and 32 bytes.
			storedDiff := len(encoded) - len(v3Report)
			assert.GreaterOrEqual(t, storedDiff, 34*depth)

			t.Logf("depth %2d: stored report %4d bytes (+%3d, +%5.1f%%), payload %4d bytes (+%3d, +%4.1f%%), TransmitRequest %4d bytes (+%3d, +%4.1f%%)",
				depth,
				len(encoded), storedDiff, pct(storedDiff, len(v3Report)),
				len(merklePayload), payloadDiff, pct(payloadDiff, len(legacyPayload)),
				merkleWire, wireDiff, pct(wireDiff, legacyWire))
		})
	}
}
