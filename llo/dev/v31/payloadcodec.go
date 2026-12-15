package llo

import (
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"

	zstdenc "github.com/smartcontractkit/chainlink-data-streams/llo/internal/zstdenc/zstd"
	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// Payload codec identifiers. The first byte of a framed payload (a blob, the
// precursor or a KV record) names the codec used for the remaining bytes, so a reader never
// has to guess and the writer stays free to fall back to raw when compression
// does not pay off.
const (
	payloadCodecRaw  byte = 0
	payloadCodecZstd byte = 1
)

// Codec each framed payload kind is written with. payloadCodecZstd compresses
// when that shrinks the payload and falls back to raw otherwise.
// payloadCodecRaw never compresses. The precursor is digested and signed and
// KV records feed the state root, so changing precursorCodec or kvRecordCodec
// changes consensus bytes and needs every oracle to switch together. Blobs are
// written with payloadCodecColumnar (see blobEncoder.compressColumnar).
const (
	precursorCodec = payloadCodecZstd
	kvRecordCodec  = payloadCodecZstd
)

// maxDecompressedBlobPayloadBytes bounds the size of a blob payload after
// decompression. A blob carries one observation's stream values, as a proto or
// in columns, so the same bound the v30 observation codec uses applies here: it is generously above any
// honest payload while keeping a malicious peer from turning a small blob into
// a huge allocation (zstd bomb).
const maxDecompressedBlobPayloadBytes = protocol.MaxDecompressedObservationLength

// MaxBlobPayloadBytes is the size of a broadcast blob payload libocr accepts,
// and is the value the factory declares as MaxBlobPayloadBytes. It bounds the
// payload as framed for broadcast (codec byte plus body), which is a different
// quantity from maxDecompressedBlobPayloadBytes: the latter is the anti-bomb
// bound applied to the decompressed bytes on the read side, and is deliberately
// looser. Enforcing this one on the write side is what stops the pump from
// broadcasting a blob every peer's libocr would reject.
const MaxBlobPayloadBytes = ocr3_1types.MaxMaxBlobPayloadBytes

// maxDecompressedPrecursorBytes bounds the raw precursor proto. It equals the
// declared libocr limit on purpose: admission keeps the raw precursor under it
// (see TestLimits_PrecursorWorstCaseFitsDeclared), so compression is headroom
// and never what makes a precursor fit.
const maxDecompressedPrecursorBytes = ocr3_1types.MaxMaxReportsPlusPrecursorBytes

// maxKVRecordBytes bounds a framed KV record both raw and framed. libocr
// rejects a value over MaxMaxKeyValueValueBytes, and the limits tests keep the
// raw worst case of every framed record under it, so compression is headroom
// here too.
const maxKVRecordBytes = ocr3_1types.MaxMaxKeyValueValueBytes

// zstd Encoder/Decoder are safe for concurrent use via EncodeAll/DecodeAll and
// are expensive to build, so a single pair is shared process-wide. Built lazily
// so a construction failure surfaces at the call site rather than in init.
var (
	payloadZstd     payloadCompressor
	payloadZstdOnce sync.Once
	payloadZstdErr  error
)

type payloadCompressor struct {
	encoder *zstdenc.Encoder
	decoder *zstd.Decoder
}

func getPayloadCompressor() (payloadCompressor, error) {
	payloadZstdOnce.Do(func() {
		// The precursor is digested and signed, and KV records feed the state
		// root, so every oracle must produce the same bytes. zstd output is
		// stable only for one encoder version and one set of options, so encode
		// with the frozen copy in llo/internal/zstdenc, which a dependency bump
		// cannot move, and pin the options that shape the output.
		// Test_Golden_Precursor and Test_Golden_KVRecords catch any change.
		// Decoding stays on the upstream module: any conforming decoder reads
		// these frames, and it keeps receiving fixes for untrusted input.
		encoder, err := zstdenc.NewWriter(nil,
			zstdenc.WithEncoderLevel(zstdenc.SpeedDefault),
			zstdenc.WithEncoderCRC(true),
			zstdenc.WithZeroFrames(false),
			// Declare the content size in every frame. Without it zstd omits
			// the size from frames under 256 bytes, and decodeFramedPayload
			// rejects a frame that does not declare it.
			zstdenc.WithSingleSegment(true),
		)
		if err != nil {
			payloadZstdErr = fmt.Errorf("new zstd encoder: %w", err)
			return
		}
		// WithDecoderMaxMemory bounds the decompressed size to a safe limit.
		// WithDecodeAllCapLimit bounds each DecodeAll call to the capacity of
		// its destination, which decodeFramedPayload sizes to the call's budget.
		decoder, err := zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(0),
			zstd.WithDecoderMaxMemory(max(maxDecompressedBlobPayloadBytes, maxDecompressedPrecursorBytes, maxKVRecordBytes)),
			zstd.WithDecodeAllCapLimit(true),
		)
		if err != nil {
			payloadZstdErr = fmt.Errorf("new zstd decoder: %w", err)
			return
		}
		payloadZstd = payloadCompressor{encoder: encoder, decoder: decoder}
	})
	return payloadZstd, payloadZstdErr
}

// encodeFramedPayload frames raw bytes behind a codec byte. With
// payloadCodecZstd it compresses them when that actually shrinks the payload.
// The choice depends only on raw and codec, so two encoders built from the same
// library version always agree on it. maxRaw bounds raw so a reader with the
// same bound can decode it, and maxFramed is the size libocr accepts. what
// names the payload in errors.
func encodeFramedPayload(raw []byte, codec byte, maxRaw, maxFramed int, what string) ([]byte, error) {
	return encodeFramedPayloadWith(raw, codec, maxRaw, maxFramed, what, func(dst, src []byte) ([]byte, error) {
		c, err := getPayloadCompressor()
		if err != nil {
			return nil, err
		}
		return c.encoder.EncodeAll(src, dst), nil
	})
}

// encodeFramedPayloadWith is encodeFramedPayload with the zstd encoder chosen
// by the caller. compress appends the frame for src to dst.
func encodeFramedPayloadWith(raw []byte, codec byte, maxRaw, maxFramed int, what string, compress func(dst, src []byte) ([]byte, error)) ([]byte, error) {
	if codec == payloadCodecRaw {
		// The codec byte must fit too, so raw gets one byte less than the
		// framed limit.
		maxRaw = min(maxRaw, maxFramed-1)
	}
	if len(raw) > maxRaw {
		// Refuse to emit a payload every peer would reject on decompression;
		// fail loudly here instead.
		return nil, fmt.Errorf("%s too large: %d > %d bytes", what, len(raw), maxRaw)
	}
	var out []byte
	switch codec {
	case payloadCodecRaw:
	case payloadCodecZstd:
		var err error
		out, err = compress([]byte{payloadCodecZstd}, raw)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown %s codec %d", what, codec)
	}
	if out == nil || len(out) >= len(raw)+1 {
		out = make([]byte, 0, len(raw)+1)
		out = append(out, payloadCodecRaw)
		out = append(out, raw...)
	}
	// A payload that compresses poorly can pass the raw check and still land
	// over the framed limit.
	if len(out) > maxFramed {
		return nil, fmt.Errorf("framed %s too large: %d > %d bytes", what, len(out), maxFramed)
	}
	return out, nil
}

// decodeFramedPayload reverses encodeFramedPayload. The payload is untrusted;
// decompressFrame bounds what it decompresses to maxOut.
func decodeFramedPayload(payload []byte, maxOut int, what string) ([]byte, error) {
	if len(payload) == 0 {
		return nil, fmt.Errorf("empty %s", what)
	}
	if maxOut <= 0 {
		return nil, fmt.Errorf("%s budget exhausted", what)
	}
	codec, body := payload[0], payload[1:]
	switch codec {
	case payloadCodecRaw:
		if len(body) > maxOut {
			return nil, fmt.Errorf("%s too large: %d > %d bytes", what, len(body), maxOut)
		}
		return body, nil
	case payloadCodecZstd:
		return decompressFrame(body, maxOut, what)
	default:
		return nil, fmt.Errorf("unknown %s codec %d", what, codec)
	}
}

// decompressFrame decompresses one zstd frame from an untrusted peer. The
// decompressed size is limited to maxOut up front via the content size the
// frame header declares, and during decompression via the capacity of the
// destination buffer, which is that declared size.
//
// The destination is allocated at the declared size before anything is
// decoded, and zstd's own streaming decoder sizes its window the same way. A
// frame of a few bytes that declares maxOut therefore costs a maxOut
// allocation before it fails, and a few hundred bytes of run length blocks
// can decode to maxOut for real. maxOut is what one frame can make every
// oracle allocate, so callers pass the tightest limit their payload has (see
// maxColumnarBlobPayloadBytes).
func decompressFrame(body []byte, maxOut int, what string) ([]byte, error) {
	c, err := getPayloadCompressor()
	if err != nil {
		return nil, err
	}
	// Every encoder here writes single-segment frames, which declare the
	// content size. Require it, so a frame without one cannot make the
	// decoder guess a buffer size, and reject an oversized frame before
	// allocating or decompressing anything.
	var hdr zstd.Header
	if err := hdr.Decode(body); err != nil {
		return nil, fmt.Errorf("decode %s header: %w", what, err)
	}
	if !hdr.HasFCS {
		return nil, fmt.Errorf("%s frame does not declare its content size", what)
	}
	if hdr.FrameContentSize > uint64(maxOut) {
		return nil, fmt.Errorf("declared decompressed %s too large: %d > %d bytes", what, hdr.FrameContentSize, maxOut)
	}
	// A hostile peer can understate the declared size. The decoder stops
	// once the output outgrows the destination capacity, so the declared
	// size holds while decompressing, not only after.
	out, err := c.decoder.DecodeAll(body, make([]byte, 0, int(hdr.FrameContentSize))) //nolint:gosec // bounded by maxOut above
	if err != nil {
		return nil, fmt.Errorf("decompress %s: %w", what, err)
	}
	// The cap limit is checked per block, so a block can overshoot it.
	if len(out) > maxOut {
		return nil, fmt.Errorf("decompressed %s too large: %d > %d bytes", what, len(out), maxOut)
	}
	return out, nil
}

// blobEncoder compresses one blob pump's payloads. Blob bytes are never
// compared across nodes, so blobs use upstream zstd at its fastest level. The
// frozen encoder is only needed for consensus bytes, which must not change
// between library versions.
//
// A pump encodes one blob at a time, so its encoder has a single worker. One
// encoder shared by every pump would either queue the pumps of a node's DONs
// behind each other or, with a worker per CPU, keep a window of history per CPU
// for the life of the process. This one is made on the first blob and dropped
// with the pump's loop.
type blobEncoder struct {
	enc *zstd.Encoder
}

func (e *blobEncoder) encoder() (*zstd.Encoder, error) {
	if e.enc != nil {
		return e.enc, nil
	}
	// Single-segment frames declare their content size, as the frozen
	// encoder's do, and decodeFramedPayload requires it.
	enc, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderCRC(true),
		zstd.WithZeroFrames(false),
		zstd.WithSingleSegment(true),
	)
	if err != nil {
		return nil, fmt.Errorf("new blob zstd encoder: %w", err)
	}
	e.enc = enc
	return enc, nil
}

// decodeBlobPayload decodes a blob payload in the LLOBlobPayloadProto
// framing, raw or zstd, as blob pumps wrote it before the columnar codec.
// Tests write it with blobEncoder.encodeProto. maxOut is a caller-supplied
// budget (see fetchBlobsAndDecodeObservation) and is clamped to
// maxDecompressedBlobPayloadBytes.
func decodeBlobPayload(payload []byte, maxOut int) ([]byte, error) {
	return decodeFramedPayload(payload, min(maxOut, maxDecompressedBlobPayloadBytes), "blob payload")
}

// encodeKVRecord frames a marshaled KV record for writing. libocr builds the
// state root from these bytes, so they must match on every oracle, as for the
// precursor.
func encodeKVRecord(raw []byte, what string) ([]byte, error) {
	return encodeFramedPayload(raw, kvRecordCodec, maxKVRecordBytes, maxKVRecordBytes, what)
}

// decodeKVRecord reverses encodeKVRecord.
func decodeKVRecord(b []byte, what string) ([]byte, error) {
	return decodeFramedPayload(b, maxKVRecordBytes, what)
}
