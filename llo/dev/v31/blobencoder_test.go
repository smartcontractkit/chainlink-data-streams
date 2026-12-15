package llo

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// Tests and benchmarks encode outside a pump, often in parallel, so they take
// encoders from a pool.
var testBlobEncoders = sync.Pool{New: func() any { return new(blobEncoder) }}

func withTestBlobEncoder(f func(*blobEncoder) ([]byte, error)) ([]byte, error) {
	e := testBlobEncoders.Get().(*blobEncoder)
	defer testBlobEncoders.Put(e)
	return f(e)
}

// encodeBlobPayload frames raw proto bytes as a pump does.
func encodeBlobPayload(raw []byte) ([]byte, error) {
	return withTestBlobEncoder(func(e *blobEncoder) ([]byte, error) { return e.encodeProto(raw) })
}

// marshalStreamValues encodes sv as a proto blob, as a pump broadcasts it.
func marshalStreamValues(sv protocol.StreamValues, cycleStartSeqNr, observedTimestampNanos uint64) ([]byte, error) {
	raw, err := marshalBlobPayloadProto(sv, cycleStartSeqNr, observedTimestampNanos)
	if err != nil || raw == nil {
		return nil, err
	}
	return encodeBlobPayload(raw)
}

func compressColumnarBlobPayload(payload []byte) ([]byte, error) {
	return withTestBlobEncoder(func(e *blobEncoder) ([]byte, error) { return e.compressColumnar(payload) })
}

func Test_blobPump_DropsEncoderWhenClosed(t *testing.T) {
	p := newBlobPump(logger.Test(t), blobPumpParams{
		bbf:                newFakeBroadcaster(),
		ds:                 mockDS(),
		configDigest:       ocrtypes.ConfigDigest{1},
		observationTimeout: tests.WaitTimeout(t),
		broadcastTimeout:   tests.WaitTimeout(t),
	})
	require.Nil(t, p.blobs.enc)
	p.Start()

	p.SetInput(pumpInputFor(2))
	p.Take(2)
	require.Eventually(t, func() bool { return p.Cycles() >= 1 }, tests.WaitTimeout(t), 10*time.Millisecond)
	p.SetInput(pumpInputFor(3))
	snap, reason := p.Take(3)
	require.NotNil(t, snap, "reason: %s", reason)

	require.True(t, p.Close())
	require.Nil(t, p.blobs.enc)
}

// encodeProto frames raw proto bytes as blob pumps did before the columnar
// codec. Nodes still decode such blobs.
func (e *blobEncoder) encodeProto(raw []byte) ([]byte, error) {
	return encodeFramedPayloadWith(raw, payloadCodecZstd, maxDecompressedBlobPayloadBytes, MaxBlobPayloadBytes, "blob payload", func(dst, src []byte) ([]byte, error) {
		enc, err := e.encoder()
		if err != nil {
			return nil, err
		}
		return enc.EncodeAll(src, dst), nil
	})
}

// marshalBlobPayloadProto serializes stream values, the seqNr the cycle that
// gathered them started in and the time Observe returned them into the blob
// payload proto, for blobEncoder.encodeProto to frame, as blob pumps did before the
// columnar codec. Returns nil when
// nothing was observed.
func marshalBlobPayloadProto(sv protocol.StreamValues, cycleStartSeqNr, observedTimestampNanos uint64) ([]byte, error) {
	pb, err := streamValuesToProto(sv)
	if err != nil {
		return nil, err
	}
	if len(pb) == 0 {
		return nil, nil
	}

	raw, err := deterministicMarshal.Marshal(&protocol.LLOBlobPayloadProto{
		CycleStartSeqNr:              cycleStartSeqNr,
		StreamValues:                 pb,
		ObservedTimestampNanoseconds: observedTimestampNanos,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal stream values: %w", err)
	}
	return raw, nil
}

func streamValuesToProto(in protocol.StreamValues) (map[uint32]*protocol.LLOStreamValue, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[uint32]*protocol.LLOStreamValue, len(in))
	for id, sv := range in {
		if sv == nil {
			// Unobserved stream; skip (matches v30 semantics of not setting a value).
			continue
		}
		pb, err := protocol.StreamValueToProto(sv)
		if err != nil {
			return nil, fmt.Errorf("stream %d: %w", id, err)
		}
		out[id] = pb
	}
	return out, nil
}
