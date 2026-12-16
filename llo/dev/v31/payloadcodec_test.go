package llo

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
)

func Test_BlobPayload_RoundTrip(t *testing.T) {
	t.Run("compressible payload uses zstd", func(t *testing.T) {
		raw := []byte(strings.Repeat("stream-values-are-repetitive", 200))
		framed, err := encodeBlobPayload(raw)
		require.NoError(t, err)
		require.Equal(t, payloadCodecZstd, framed[0])
		assert.Less(t, len(framed), len(raw))

		got, err := decodeBlobPayload(framed, maxDecompressedBlobPayloadBytes)
		require.NoError(t, err)
		assert.Equal(t, raw, got)
	})

	t.Run("incompressible payload falls back to raw", func(t *testing.T) {
		// zstd cannot shrink a short high-entropy payload, so the encoder must
		// not pay the framing overhead of compressing it.
		raw := []byte{0x9f, 0x1c, 0x00, 0xd3, 0x7a}
		framed, err := encodeBlobPayload(raw)
		require.NoError(t, err)
		require.Equal(t, payloadCodecRaw, framed[0])
		assert.Equal(t, len(raw)+1, len(framed))

		got, err := decodeBlobPayload(framed, maxDecompressedBlobPayloadBytes)
		require.NoError(t, err)
		assert.Equal(t, raw, got)
	})

	t.Run("empty payload", func(t *testing.T) {
		framed, err := encodeBlobPayload(nil)
		require.NoError(t, err)
		got, err := decodeBlobPayload(framed, maxDecompressedBlobPayloadBytes)
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

func Test_encodeFramedPayload_Codec(t *testing.T) {
	compressible := []byte(strings.Repeat("stream-values-are-repetitive", 200))

	t.Run("raw codec never compresses", func(t *testing.T) {
		framed, err := encodeFramedPayload(compressible, payloadCodecRaw, len(compressible), len(compressible)+1, "test")
		require.NoError(t, err)
		require.Equal(t, payloadCodecRaw, framed[0])
		assert.Equal(t, compressible, framed[1:])

		got, err := decodeFramedPayload(framed, len(compressible), "test")
		require.NoError(t, err)
		assert.Equal(t, compressible, got)
	})

	t.Run("raw codec reserves the codec byte", func(t *testing.T) {
		// maxRaw equals maxFramed, as for the precursor and KV records, so a
		// raw payload at the limit cannot fit behind the codec byte.
		_, err := encodeFramedPayload(compressible, payloadCodecRaw, len(compressible), len(compressible), "test")
		require.ErrorContains(t, err, "test too large")

		framed, err := encodeFramedPayload(compressible[1:], payloadCodecRaw, len(compressible), len(compressible), "test")
		require.NoError(t, err)
		assert.Len(t, framed, len(compressible))
	})

	t.Run("zstd codec compresses at the shared limit", func(t *testing.T) {
		framed, err := encodeFramedPayload(compressible, payloadCodecZstd, len(compressible), len(compressible), "test")
		require.NoError(t, err)
		require.Equal(t, payloadCodecZstd, framed[0])
	})

	t.Run("unknown codec", func(t *testing.T) {
		_, err := encodeFramedPayload(compressible, 0xff, len(compressible), len(compressible)+1, "test")
		require.ErrorContains(t, err, "unknown test codec 255")
	})
}

func Test_BlobPayload_MarshalStreamValuesRoundTrip(t *testing.T) {
	sv := make(protocol.StreamValues, 500)
	for i := uint32(0); i < 500; i++ {
		sv[i] = protocol.ToDecimal(decimal.NewFromInt(int64(i)))
	}
	payload, err := marshalStreamValues(sv, 1, 0)
	require.NoError(t, err)
	require.Equal(t, payloadCodecZstd, payload[0])

	raw, err := decodeBlobPayload(payload, maxDecompressedBlobPayloadBytes)
	require.NoError(t, err)
	chunk := &protocol.LLOBlobPayloadProto{}
	require.NoError(t, proto.Unmarshal(raw, chunk))
	assert.Len(t, chunk.StreamValues, 500)
}

func Test_decodeBlobPayload_Errors(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		_, err := decodeBlobPayload(nil, maxDecompressedBlobPayloadBytes)
		require.ErrorContains(t, err, "empty blob payload")
	})

	t.Run("unknown codec", func(t *testing.T) {
		_, err := decodeBlobPayload([]byte{0x7f, 0x01, 0x02}, maxDecompressedBlobPayloadBytes)
		require.ErrorContains(t, err, "unknown blob payload codec 127")
	})

	t.Run("corrupt zstd body", func(t *testing.T) {
		_, err := decodeBlobPayload([]byte{payloadCodecZstd, 0xde, 0xad, 0xbe, 0xef}, maxDecompressedBlobPayloadBytes)
		require.ErrorContains(t, err, "blob payload header")
	})

	t.Run("zstd bomb is rejected without allocating", func(t *testing.T) {
		enc, err := zstd.NewWriter(nil)
		require.NoError(t, err)
		bomb := enc.EncodeAll(make([]byte, maxDecompressedBlobPayloadBytes+1), []byte{payloadCodecZstd})
		require.Less(t, len(bomb), 1<<20, "bomb should be tiny on the wire")

		_, err = decodeBlobPayload(bomb, maxDecompressedBlobPayloadBytes)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "blob payload")
	})

	t.Run("budget tighter than the per-blob cap is enforced", func(t *testing.T) {
		framed, err := encodeBlobPayload(make([]byte, 4096))
		require.NoError(t, err)

		_, err = decodeBlobPayload(framed, 1024)
		require.ErrorContains(t, err, "blob payload too large")

		_, err = decodeBlobPayload(framed, 0)
		require.ErrorContains(t, err, "budget exhausted")

		got, err := decodeBlobPayload(framed, 4096)
		require.NoError(t, err)
		assert.Len(t, got, 4096)
	})
}

func Test_decodeBlobPayload_RejectsUndeclaredSize(t *testing.T) {
	// A streaming encoder does not know the content size up front, so the frame
	// omits it. Decoding it would need a buffer sized to the whole budget.
	var buf bytes.Buffer
	buf.WriteByte(payloadCodecZstd)
	enc, err := zstd.NewWriter(&buf)
	require.NoError(t, err)
	_, err = enc.Write(make([]byte, 1<<20))
	require.NoError(t, err)
	require.NoError(t, enc.Close())

	var hdr zstd.Header
	require.NoError(t, hdr.Decode(buf.Bytes()[1:]))
	require.False(t, hdr.HasFCS)

	_, err = decodeBlobPayload(buf.Bytes(), 1<<20)
	require.ErrorContains(t, err, "frame does not declare its content size")
}

func Test_decodeBlobPayload_RejectsUnderstatedSize(t *testing.T) {
	framed, err := encodeBlobPayload(make([]byte, 4096))
	require.NoError(t, err)
	require.Equal(t, payloadCodecZstd, framed[0])

	// Rewrite the declared size to 1024 without touching the blocks.
	hostile, err := zstd.NewWriter(nil, zstd.WithEncoderCRC(true), zstd.WithSingleSegment(true))
	require.NoError(t, err)
	small := hostile.EncodeAll(make([]byte, 1024), nil)
	var smallHdr, hdr zstd.Header
	require.NoError(t, smallHdr.Decode(small))
	require.NoError(t, hdr.Decode(framed[1:]))
	require.Equal(t, smallHdr.HeaderSize, hdr.HeaderSize)
	understated := append([]byte{payloadCodecZstd}, small[:smallHdr.HeaderSize]...)
	understated = append(understated, framed[1+hdr.HeaderSize:]...)

	// Stopped while decompressing, not by the length check after it. A single
	// segment frame sizes its window to the declared size, so the window check
	// fires before the capacity limit.
	_, err = decodeBlobPayload(understated, 1<<20)
	require.ErrorContains(t, err, "decompress blob payload")
}

func Test_encodeBlobPayload_DeclaresContentSize(t *testing.T) {
	// zstd omits the size from frames under 256 bytes unless they are single
	// segment, so cover both sides of that boundary.
	for _, n := range []int{64, 255, 256, 4096} {
		framed, err := encodeBlobPayload(make([]byte, n))
		require.NoError(t, err)
		require.Equal(t, payloadCodecZstd, framed[0], "n=%d", n)
		var hdr zstd.Header
		require.NoError(t, hdr.Decode(framed[1:]))
		require.True(t, hdr.HasFCS, "n=%d", n)
		assert.Equal(t, uint64(n), hdr.FrameContentSize, "n=%d", n)
	}
}

func Test_encodeBlobPayload_RejectsOversized(t *testing.T) {
	_, err := encodeBlobPayload(make([]byte, maxDecompressedBlobPayloadBytes+1))
	require.ErrorContains(t, err, "blob payload too large")
}

func Test_encodePrecursor_DeterministicAcrossGoroutines(t *testing.T) {
	// libocr digests the framed precursor, so every encode of the same value
	// must produce the same bytes, including encodes that share the encoder.
	want, err := encodePrecursor(goldenPrecursor())
	require.NoError(t, err)
	require.Equal(t, payloadCodecZstd, precursorFrame(t, want)[0])

	var wg sync.WaitGroup
	got := make([][]byte, 16)
	for i := range got {
		wg.Go(func() {
			b, err := encodePrecursor(goldenPrecursor())
			assert.NoError(t, err)
			got[i] = b
		})
	}
	wg.Wait()
	for _, b := range got {
		require.Equal(t, []byte(want), b)
	}
}

func Test_decodePrecursor_Framing(t *testing.T) {
	channelState, raw, err := marshalPrecursor(goldenPrecursor())
	require.NoError(t, err)
	prefix := append(binary.AppendUvarint([]byte{precursorFormat}, uint64(len(channelState))), channelState...)

	t.Run("unframed proto is rejected", func(t *testing.T) {
		_, err := decodePrecursor(append(slices.Clip(prefix), raw...))
		require.ErrorContains(t, err, "unknown precursor codec")
	})
	t.Run("raw codec decodes", func(t *testing.T) {
		b := append(append(slices.Clip(prefix), payloadCodecRaw), raw...)
		require.Equal(t, normalizePrecursor(t, goldenPrecursor()), decodeResolvedPrecursor(t, b))
	})
	t.Run("channel state past the end is rejected", func(t *testing.T) {
		_, err := decodePrecursor([]byte{precursorFormat, 5, 1, 2})
		require.ErrorContains(t, err, "truncated")
	})
	t.Run("empty input is rejected", func(t *testing.T) {
		_, err := decodePrecursor(nil)
		require.ErrorContains(t, err, "empty precursor")
		_, err = decodePrecursor([]byte{precursorFormat})
		require.ErrorContains(t, err, "truncated")
	})
	t.Run("another format is rejected", func(t *testing.T) {
		// The layout before precursorFormat started with its frame's codec.
		for _, first := range []byte{payloadCodecRaw, payloadCodecZstd, precursorFormat + 1} {
			b := append([]byte{first}, prefix[1:]...)
			b = append(append(b, payloadCodecRaw), raw...)
			_, err := decodePrecursor(b)
			require.ErrorContains(t, err, "precursor format")
		}
	})
	t.Run("declared size above the bound is rejected", func(t *testing.T) {
		c, err := getPayloadCompressor()
		require.NoError(t, err)
		bomb := c.encoder.EncodeAll(make([]byte, maxDecompressedPrecursorBytes+1), []byte{precursorFormat, 0, payloadCodecZstd})
		_, err = decodePrecursor(bomb)
		require.ErrorContains(t, err, "declared decompressed precursor too large")
	})
	t.Run("raw above the bound is not encoded", func(t *testing.T) {
		_, err := framePrecursor(nil, make([]byte, maxDecompressedPrecursorBytes+1))
		require.ErrorContains(t, err, "precursor too large")
	})
	t.Run("channel state above the bound is not encoded", func(t *testing.T) {
		_, err := framePrecursor(make([]byte, ocr3_1types.MaxMaxReportsPlusPrecursorBytes), nil)
		require.ErrorContains(t, err, "precursor channel state too large")
	})
}
