package dataengine

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"

	"github.com/smartcontractkit/chainlink-data-streams/rpc"
)

// nopORM lets a server run without a database. The transmit loop only reaches
// the ORM from the persistence manager's background flush, and these tests
// never start it.
type nopORM struct{}

func (nopORM) DonID() uint32                                          { return 1 }
func (nopORM) Insert(context.Context, []*Transmission) error          { return nil }
func (nopORM) Delete(context.Context, [][32]byte) error               { return nil }
func (nopORM) Prune(context.Context, string, int, int) (int64, error) { return 0, nil }
func (nopORM) Get(context.Context, string, int, time.Duration) ([]*Transmission, error) {
	return nil, nil
}

// runTransmitLoop sends one transmission through a transmit loop on s. It
// returns the fields of the first entry logged with msg.
func runTransmitLoop(t *testing.T, s *server, logs *observer.ObservedLogs, msg string) map[string]any {
	t.Helper()
	q := newMockQ()
	s.q = q

	stop := make(chan struct{})
	wg := &sync.WaitGroup{}
	wg.Add(1)
	go s.spawnTransmitLoop(stop, wg, "1")
	t.Cleanup(func() {
		close(stop)
		q.Close()
		wg.Wait()
	})
	q.Push(makeValidTransmission())

	require.Eventually(t, func() bool { return logs.FilterMessage(msg).Len() > 0 }, tests.WaitTimeout(t), 5*time.Millisecond)
	return logs.FilterMessage(msg).All()[0].ContextMap()
}

// withCountingCore counts calls to With, which would encode the fields of
// every send even when nothing is logged.
type withCountingCore struct {
	zapcore.Core
	withs *atomic.Int64
}

func (c withCountingCore) With(fields []zapcore.Field) zapcore.Core {
	c.withs.Add(1)
	return withCountingCore{c.Core.With(fields), c.withs}
}

func newObservedServer(t *testing.T, lvl zapcore.Level, cfg QueueConfig, c rpc.Client) (*server, *observer.ObservedLogs, *atomic.Int64) {
	core, logs := observer.New(lvl)
	withs := &atomic.Int64{}
	lggr := logger.NewWithCores(withCountingCore{core, withs})
	return newServer(lggr, false, cfg, c, nopORM{}, sURL), logs, withs
}

func Test_server_TransmitLogs(t *testing.T) {
	want := makeValidTransmission().Hash()
	wantHash := hex.EncodeToString(want[:])

	t.Run("a failed transmit logs the transmission and the request", func(t *testing.T) {
		s, logs, _ := newObservedServer(t, zapcore.DebugLevel, mockCfg{}, &MockGRPCClient{TransmitF: func(context.Context, *rpc.TransmitRequest) (*rpc.TransmitResponse, error) {
			return nil, errors.New("connection refused")
		}})
		fields := runTransmitLoop(t, s, logs, "Transmit report failed")
		assert.Equal(t, wantHash, fields["transmissionHash"])
		assert.Contains(t, fields, "transmission")
		assert.Contains(t, fields, "req.ReportFormat")
		assert.Equal(t, "connection refused", fields["err"])
	})

	t.Run("a server error logs the transmission and the request", func(t *testing.T) {
		s, logs, _ := newObservedServer(t, zapcore.DebugLevel, mockCfg{}, &MockGRPCClient{TransmitF: func(context.Context, *rpc.TransmitRequest) (*rpc.TransmitResponse, error) {
			return &rpc.TransmitResponse{Code: 1, Error: "bad report"}, nil
		}})
		fields := runTransmitLoop(t, s, logs, "Transmit report failed; mercury server returned error")
		assert.Equal(t, wantHash, fields["transmissionHash"])
		assert.Contains(t, fields, "response")
		assert.Contains(t, fields, "req.Payload")
		assert.Contains(t, fields, "req.ReportFormat")
	})

	t.Run("a server error in a batch logs the transmission and the request", func(t *testing.T) {
		s, logs, _ := newObservedServer(t, zapcore.DebugLevel, mockBatchCfg{}, &MockGRPCClient{TransmitBatchF: func(_ context.Context, reqs []*rpc.TransmitRequest, _ rpc.BatchEncoding) (*rpc.TransmitBatchResponse, error) {
			res := &rpc.TransmitBatchResponse{}
			for range reqs {
				res.Results = append(res.Results, &rpc.TransmitResponse{Code: 1, Error: "bad report"})
			}
			return res, nil
		}})
		fields := runTransmitLoop(t, s, logs, "Transmit report failed; mercury server returned error")
		assert.Equal(t, wantHash, fields["transmissionHash"])
		assert.Contains(t, fields, "req.Payload")
		assert.Contains(t, fields, "req.ReportFormat")
	})

	t.Run("a success builds no child logger", func(t *testing.T) {
		s, logs, withs := newObservedServer(t, zapcore.InfoLevel, mockCfg{}, &MockGRPCClient{TransmitF: func(context.Context, *rpc.TransmitRequest) (*rpc.TransmitResponse, error) {
			return &rpc.TransmitResponse{}, nil
		}})
		before := withs.Load()
		s.q = newMockQ()
		require.Equal(t, sendDone, s.transmitSingle(t.Context(), "1", makeValidTransmission()))
		assert.Equal(t, before, withs.Load())
		assert.Zero(t, logs.Len())
	})
}

func Test_server_rateLimitedLogError(t *testing.T) {
	s, logs, _ := newObservedServer(t, zapcore.DebugLevel, mockCfg{}, &MockGRPCClient{})
	for range 20_000 {
		s.rateLimitedLogError("failed", "boom", []any{"k", "v"})
	}

	single := logs.FilterMessage("failed").All()
	require.Len(t, single, 10)
	assert.Equal(t, "v", single[0].ContextMap()["k"])

	var total int64
	summaries := logs.FilterMessageSnippet("failures)").All()
	for _, e := range summaries {
		fields := e.ContextMap()
		assert.NotContains(t, fields, "k", "a summary spans many reports")
		total += fields["nErrs"].(int64)
	}
	assert.Equal(t, "failed (90 failures)", summaries[0].Message)
	assert.Equal(t, "failed (10000 failures)", summaries[len(summaries)-1].Message)
	assert.Equal(t, int64(20_000), int64(len(single))+total)

	s.resetConsecutiveTransmitFailures()
	s.rateLimitedLogError("failed", "boom", nil)
	assert.Len(t, logs.FilterMessage("failed").All(), 11)
}

func Benchmark_server_transmitSingle(b *testing.B) {
	lggr := logger.NewWithSync(io.Discard)
	c := &MockGRPCClient{TransmitF: func(context.Context, *rpc.TransmitRequest) (*rpc.TransmitResponse, error) {
		return &rpc.TransmitResponse{}, nil
	}}
	s := newServer(lggr, false, mockCfg{}, c, nopORM{}, sURL)
	s.q = newMockQ()
	tr := makeValidTransmission()
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		s.transmitSingle(ctx, "1", tr)
	}
}
