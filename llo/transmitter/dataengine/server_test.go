package dataengine

import (
	"context"
	"encoding/hex"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"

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

// runTransmitLoop sends one transmission through a transmit loop whose client
// answers with transmit. It returns what was logged at debug and above once the
// loop has logged msg.
func runTransmitLoop(t *testing.T, msg string, transmit func(context.Context, *rpc.TransmitRequest) (*rpc.TransmitResponse, error)) map[string]any {
	t.Helper()
	lggr, logs := logger.TestObserved(t, zapcore.DebugLevel)
	s := newServer(lggr, false, mockCfg{}, &MockGRPCClient{TransmitF: transmit}, nopORM{}, sURL)
	q := newMockQ()
	s.q = q

	stop := make(chan struct{})
	wg := &sync.WaitGroup{}
	wg.Add(1)
	go s.spawnTransmitLoop(stop, wg, "1")
	q.Push(makeValidTransmission())

	require.Eventually(t, func() bool { return logs.FilterMessage(msg).Len() > 0 }, tests.WaitTimeout(t), 5*time.Millisecond)
	close(stop)
	q.Close()
	wg.Wait()
	return logs.FilterMessage(msg).All()[0].ContextMap()
}

func Test_server_TransmitLogs(t *testing.T) {
	want := makeValidTransmission().Hash()

	t.Run("a failed transmit logs the transmission and the request", func(t *testing.T) {
		fields := runTransmitLoop(t, "Transmit report failed", func(context.Context, *rpc.TransmitRequest) (*rpc.TransmitResponse, error) {
			return nil, errors.New("connection refused")
		})
		assert.Equal(t, hex.EncodeToString(want[:]), fields["transmissionHash"])
		assert.Contains(t, fields, "transmission")
		assert.Contains(t, fields, "req.ReportFormat")
		assert.Equal(t, "connection refused", fields["err"])
	})
}
