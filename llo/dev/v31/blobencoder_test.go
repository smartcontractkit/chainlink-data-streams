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
	for _, columnar := range []bool{false, true} {
		t.Run(fmt.Sprint("columnar=", columnar), func(t *testing.T) {
			p := newBlobPump(logger.Test(t), blobPumpParams{
				bbf:                newFakeBroadcaster(),
				ds:                 mockDS(),
				configDigest:       ocrtypes.ConfigDigest{1},
				observationTimeout: tests.WaitTimeout(t),
				broadcastTimeout:   tests.WaitTimeout(t),
				columnar:           columnar,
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
		})
	}
}
