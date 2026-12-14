package dataengine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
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
			return results(0, DuplicateReport, 1), nil
		}}
		s := newServer(logger.Test(t), true, mockBatchCfg{}, c, orm, sURL)
		_, stop := run(t, s, 3)
		defer stop()

		call := next(t, calls)
		assert.Len(t, call.reqs, 3)
		assert.Equal(t, rpc.BatchEncoding_BATCH_ENCODING_ZSTD, call.encoding)
		want, err := s.pack(makeValidTransmission())
		require.NoError(t, err)
		assert.Equal(t, want.Payload, call.reqs[0].Payload)
		assert.Empty(t, calls, "server results are not retried")
	})

	for name, fail := range map[string]func() (*rpc.TransmitBatchResponse, error){
		"transport error": func() (*rpc.TransmitBatchResponse, error) { return nil, errors.New("connection reset") },
		"whole batch rejected": func() (*rpc.TransmitBatchResponse, error) {
			return &rpc.TransmitBatchResponse{Code: 1, Error: "bad batch"}, nil
		},
		"result count mismatch": func() (*rpc.TransmitBatchResponse, error) { return results(0, 0), nil },
	} {
		t.Run(name+" retries every report", func(t *testing.T) {
			calls := make(chan batchCall, 10)
			var n int
			c := &MockGRPCClient{TransmitBatchF: func(_ context.Context, reqs []*rpc.TransmitRequest, enc rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
				calls <- batchCall{reqs, enc}
				n++
				if n == 1 {
					return fail()
				}
				return results(make([]int32, len(reqs))...), nil
			}}
			s := newServer(logger.Test(t), true, mockBatchCfg{}, c, orm, sURL)
			_, stop := run(t, s, 3)
			defer stop()

			assert.Len(t, next(t, calls).reqs, 3)
			assert.Len(t, next(t, calls).reqs, 3)
		})
	}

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

	t.Run("falls back to single reports on Unimplemented", func(t *testing.T) {
		single := make(chan *rpc.TransmitRequest, 10)
		c := &MockGRPCClient{
			TransmitBatchF: func(context.Context, []*rpc.TransmitRequest, rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
				return nil, status.Error(codes.Unimplemented, "unknown service rpc.BatchTransmitter")
			},
			TransmitF: func(_ context.Context, in *rpc.TransmitRequest) (*rpc.TransmitResponse, error) {
				single <- in
				return &rpc.TransmitResponse{}, nil
			},
		}
		s := newServer(logger.Test(t), true, mockBatchCfg{}, c, orm, sURL)
		_, stop := run(t, s, 2)
		defer stop()

		for range 2 {
			select {
			case <-single:
			case <-time.After(tests.WaitTimeout(t)):
				t.Fatal("expected a single report transmit")
			}
		}
		assert.False(t, s.batching())
	})
}
