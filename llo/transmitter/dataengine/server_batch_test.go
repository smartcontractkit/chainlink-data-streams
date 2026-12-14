package dataengine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"

	"github.com/smartcontractkit/chainlink-data-streams/mercury/testutils"
	"github.com/smartcontractkit/chainlink-data-streams/rpc"
)

type mockBatchCfg struct {
	mockCfg
	maxReports  uint32
	maxBytes    uint32
	compression string
}

func (m mockBatchCfg) TransmitBatchEnabled() bool         { return true }
func (m mockBatchCfg) TransmitBatchMaxReports() uint32    { return m.maxReports }
func (m mockBatchCfg) TransmitBatchMaxBytes() uint32      { return m.maxBytes }
func (m mockBatchCfg) TransmitBatchLinger() time.Duration { return 0 }
func (m mockBatchCfg) TransmitBatchCompression() string   { return m.compression }

type batchCall struct {
	reqs     []*rpc.TransmitRequest
	encoding rpc.BatchEncoding
}

func Test_Server_TransmitBatch(t *testing.T) {
	const donIDStr = "555"
	db := testutils.NewSqlxDB(t)
	orm := NewORM(db, 123456)

	// run starts one transmit loop over q with n transmissions already queued.
	run := func(t *testing.T, s *server, n int) (q *mockQ, stop func()) {
		q = newMockQ()
		s.q = q
		for range n {
			q.Push(makeValidTransmission())
		}
		wg := &sync.WaitGroup{}
		wg.Add(1)
		stopCh := make(chan struct{})
		go s.spawnTransmitLoop(stopCh, wg, donIDStr)
		return q, func() {
			close(stopCh)
			q.Close()
			wg.Wait()
		}
	}
	results := func(codes ...int32) *rpc.TransmitBatchResponse {
		res := &rpc.TransmitBatchResponse{}
		for _, c := range codes {
			r := &rpc.TransmitResponse{Code: c}
			if c != 0 {
				r.Error = "server error"
			}
			res.Results = append(res.Results, r)
		}
		return res
	}
	nextSingle := func(t *testing.T, ch <-chan *rpc.TransmitRequest) {
		select {
		case <-ch:
		case <-time.After(tests.WaitTimeout(t)):
			t.Fatal("expected a single report transmit")
		}
	}
	next := func(t *testing.T, ch <-chan batchCall) batchCall {
		select {
		case call := <-ch:
			return call
		case <-time.After(tests.WaitTimeout(t)):
			t.Fatal("expected a batch to be sent")
			return batchCall{}
		}
	}

	t.Run("settings", func(t *testing.T) {
		lggr := logger.Sugared(logger.Test(t))
		c := &MockGRPCClient{}
		assert.False(t, newBatchSettings(lggr, mockCfg{}, c).enabled)

		s := newBatchSettings(lggr, mockBatchCfg{}, c)
		assert.True(t, s.enabled)
		assert.Equal(t, DefaultTransmitBatchMaxReports, s.maxReports)
		assert.Equal(t, DefaultTransmitBatchMaxBytes, s.maxBytes)
		assert.Equal(t, rpc.BatchEncoding_BATCH_ENCODING_ZSTD, s.encoding)

		s = newBatchSettings(lggr, mockBatchCfg{maxReports: 7, maxBytes: 9, compression: "none"}, c)
		assert.Equal(t, 7, s.maxReports)
		assert.Equal(t, 9, s.maxBytes)
		assert.Equal(t, rpc.BatchEncoding_BATCH_ENCODING_NONE, s.encoding)
	})

	t.Run("sends queued reports in one batch and handles each result", func(t *testing.T) {
		calls := make(chan batchCall, 10)
		c := &MockGRPCClient{TransmitBatchF: func(_ context.Context, reqs []*rpc.TransmitRequest, enc rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
			calls <- batchCall{reqs, enc}
			return results([]int32{0, DuplicateReport, 1}[:len(reqs)]...), nil
		}}
		s := newServer(logger.Test(t), true, mockBatchCfg{}, c, orm, sURL)
		q, stop := run(t, s, 3)
		defer stop()

		call := next(t, calls)
		assert.Len(t, call.reqs, 3)
		assert.Equal(t, rpc.BatchEncoding_BATCH_ENCODING_ZSTD, call.encoding)
		want, err := s.pack(makeValidTransmission())
		require.NoError(t, err)
		assert.Equal(t, want.Payload, call.reqs[0].Payload)

		// A retried report would be queued ahead of this one.
		q.Push(makeValidTransmission())
		assert.Len(t, next(t, calls).reqs, 1, "server results are not retried")
	})

	t.Run("transport error retries every report", func(t *testing.T) {
		calls := make(chan batchCall, 10)
		var n int
		c := &MockGRPCClient{TransmitBatchF: func(_ context.Context, reqs []*rpc.TransmitRequest, enc rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
			calls <- batchCall{reqs, enc}
			n++
			if n == 1 {
				return nil, errors.New("connection reset")
			}
			return results(make([]int32, len(reqs))...), nil
		}}
		s := newServer(logger.Test(t), true, mockBatchCfg{}, c, orm, sURL)
		_, stop := run(t, s, 3)
		defer stop()

		assert.Len(t, next(t, calls).reqs, 3)
		assert.Len(t, next(t, calls).reqs, 3)
	})

	for name, fail := range map[string]func() (*rpc.TransmitBatchResponse, error){
		"whole batch rejected": func() (*rpc.TransmitBatchResponse, error) {
			return &rpc.TransmitBatchResponse{Code: 1, Error: "bad batch"}, nil
		},
		"result count mismatch": func() (*rpc.TransmitBatchResponse, error) { return results(), nil },
		"InvalidArgument": func() (*rpc.TransmitBatchResponse, error) {
			return nil, status.Error(codes.InvalidArgument, "report batch is above the limit")
		},
		"ResourceExhausted": func() (*rpc.TransmitBatchResponse, error) {
			return nil, status.Error(codes.ResourceExhausted, "message larger than max")
		},
	} {
		t.Run(name+" sends the batch again in halves", func(t *testing.T) {
			calls := make(chan batchCall, 10)
			single := make(chan *rpc.TransmitRequest, 10)
			c := &MockGRPCClient{
				TransmitBatchF: func(_ context.Context, reqs []*rpc.TransmitRequest, enc rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
					calls <- batchCall{reqs, enc}
					return fail()
				},
				TransmitF: func(_ context.Context, in *rpc.TransmitRequest) (*rpc.TransmitResponse, error) {
					single <- in
					return &rpc.TransmitResponse{}, nil
				},
			}
			s := newServer(logger.Test(t), true, mockBatchCfg{}, c, orm, sURL)
			rejected := counterValue(t, s.transmitBatchRejectedCount)
			connErrors := counterValue(t, s.transmitConnectionErrorCount)
			q, stop := run(t, s, 3)
			defer stop()

			// 3 is rejected and split into 1 and 2. The 2 is rejected and
			// split into 1 and 1. Single reports go unary.
			assert.Len(t, next(t, calls).reqs, 3)
			assert.Len(t, next(t, calls).reqs, 2)
			for range 3 {
				nextSingle(t, single)
			}
			assert.Empty(t, calls, "a rejected batch is not resent")
			assert.Empty(t, q.ch)
			assert.True(t, s.batching())
			assert.InDelta(t, rejected+2, counterValue(t, s.transmitBatchRejectedCount), 0)
			assert.InDelta(t, connErrors, counterValue(t, s.transmitConnectionErrorCount), 0)
		})
	}

	t.Run("halves a batch until the server accepts it", func(t *testing.T) {
		calls := make(chan batchCall, 10)
		c := &MockGRPCClient{TransmitBatchF: func(_ context.Context, reqs []*rpc.TransmitRequest, enc rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
			calls <- batchCall{reqs, enc}
			if len(reqs) > 2 {
				return nil, status.Error(codes.ResourceExhausted, "message larger than max")
			}
			return results(make([]int32, len(reqs))...), nil
		}}
		s := newServer(logger.Test(t), true, mockBatchCfg{}, c, orm, sURL)
		q, stop := run(t, s, 4)
		defer stop()

		assert.Len(t, next(t, calls).reqs, 4)
		assert.Len(t, next(t, calls).reqs, 2)
		assert.Len(t, next(t, calls).reqs, 2)
		q.Push(makeValidTransmission())
		assert.Len(t, next(t, calls).reqs, 1, "accepted halves are not resent")
	})

	t.Run("transport error while halving queues every unsent report", func(t *testing.T) {
		calls := make(chan batchCall, 10)
		var n int
		c := &MockGRPCClient{TransmitBatchF: func(_ context.Context, reqs []*rpc.TransmitRequest, enc rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
			calls <- batchCall{reqs, enc}
			n++
			switch n {
			case 1:
				return &rpc.TransmitBatchResponse{Code: 1, Error: "bad batch"}, nil
			case 2:
				return nil, errors.New("connection reset")
			}
			return results(make([]int32, len(reqs))...), nil
		}}
		s := newServer(logger.Test(t), true, mockBatchCfg{}, c, orm, sURL)
		_, stop := run(t, s, 4)
		defer stop()

		assert.Len(t, next(t, calls).reqs, 4)
		assert.Len(t, next(t, calls).reqs, 2)
		// Both halves went back on the queue and come out as one batch.
		assert.Len(t, next(t, calls).reqs, 4)
	})

	t.Run("sends a report above the byte limit on its own", func(t *testing.T) {
		single := make(chan *rpc.TransmitRequest, 10)
		c := &MockGRPCClient{
			TransmitBatchF: func(context.Context, []*rpc.TransmitRequest, rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
				t.Error("unexpected batch")
				return nil, errors.New("unexpected batch")
			},
			TransmitF: func(_ context.Context, in *rpc.TransmitRequest) (*rpc.TransmitResponse, error) {
				single <- in
				return &rpc.TransmitResponse{}, nil
			},
		}
		// One report is about 900 bytes.
		s := newServer(logger.Test(t), true, mockBatchCfg{maxBytes: 100}, c, orm, sURL)
		_, stop := run(t, s, 2)
		defer stop()

		for range 2 {
			nextSingle(t, single)
		}
	})

	t.Run("drops a report that cannot be encoded", func(t *testing.T) {
		calls := make(chan batchCall, 10)
		c := &MockGRPCClient{TransmitBatchF: func(_ context.Context, reqs []*rpc.TransmitRequest, enc rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
			calls <- batchCall{reqs, enc}
			return results(make([]int32, len(reqs))...), nil
		}}
		s := newServer(logger.Test(t), true, mockBatchCfg{}, c, orm, sURL)
		encodeErrors := counterValue(t, s.transmitEncodeErrorCount)
		q, stop := run(t, s, 0)
		defer stop()

		unencodable := makeValidTransmission()
		unencodable.Report.Info.ReportFormat = llotypes.ReportFormat(255)
		q.Push(unencodable)
		q.Push(makeValidTransmission())

		assert.Len(t, next(t, calls).reqs, 1)
		assert.Empty(t, q.ch)
		assert.InDelta(t, encodeErrors+1, counterValue(t, s.transmitEncodeErrorCount), 0)
	})

	t.Run("splits at the byte limit and keeps the rest queued", func(t *testing.T) {
		calls := make(chan batchCall, 10)
		c := &MockGRPCClient{TransmitBatchF: func(_ context.Context, reqs []*rpc.TransmitRequest, enc rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
			calls <- batchCall{reqs, enc}
			return results(make([]int32, len(reqs))...), nil
		}}
		// One report is about 900 bytes, so two do not fit.
		s := newServer(logger.Test(t), true, mockBatchCfg{maxBytes: 1200}, c, orm, sURL)
		_, stop := run(t, s, 3)
		defer stop()

		for range 3 {
			assert.Len(t, next(t, calls).reqs, 1)
		}
	})

	t.Run("falls back to single reports on Unimplemented and probes again", func(t *testing.T) {
		calls := make(chan batchCall, 10)
		single := make(chan *rpc.TransmitRequest, 10)
		var unimplemented atomic.Bool
		unimplemented.Store(true)
		c := &MockGRPCClient{
			TransmitBatchF: func(_ context.Context, reqs []*rpc.TransmitRequest, enc rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
				calls <- batchCall{reqs, enc}
				if unimplemented.Load() {
					return nil, status.Error(codes.Unimplemented, "unknown service rpc.BatchTransmitter")
				}
				return results(make([]int32, len(reqs))...), nil
			},
			TransmitF: func(_ context.Context, in *rpc.TransmitRequest) (*rpc.TransmitResponse, error) {
				single <- in
				return &rpc.TransmitResponse{}, nil
			},
		}
		s := newServer(logger.Test(t), true, mockBatchCfg{}, c, orm, sURL)
		q, stop := run(t, s, 2)
		defer stop()

		assert.Len(t, next(t, calls).reqs, 2)
		for range 2 {
			nextSingle(t, single)
		}
		assert.False(t, s.batching())

		// The server is upgraded and the probe interval passes. A loop already
		// waiting in BlockingPop sends its next report singly, so push until a
		// batch probe goes out.
		unimplemented.Store(false)
		s.batchUnsupportedUntil.Store(1)
		q.Push(makeValidTransmission())
		select {
		case call := <-calls:
			assert.Len(t, call.reqs, 1)
		case <-single:
			q.Push(makeValidTransmission())
			assert.Len(t, next(t, calls).reqs, 1)
		case <-time.After(tests.WaitTimeout(t)):
			t.Fatal("expected a transmit")
		}
		assert.Eventually(t, func() bool { return s.batchUnsupportedUntil.Load() == 0 }, tests.WaitTimeout(t), 10*time.Millisecond)
	})

	t.Run("one loop probes once the interval passes", func(t *testing.T) {
		s := newServer(logger.Test(t), true, mockBatchCfg{}, &MockGRPCClient{}, orm, sURL)
		assert.True(t, s.batching())
		s.batchUnsupportedUntil.Store(s.batchNow() + int64(time.Hour))
		assert.False(t, s.batching())
		s.batchUnsupportedUntil.Store(1)
		assert.True(t, s.batching(), "the first loop probes")
		assert.False(t, s.batching(), "the others wait for the probe")
	})
}
