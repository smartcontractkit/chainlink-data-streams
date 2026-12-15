package dataengine

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jpillora/backoff"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	ocr2types "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils"

	"github.com/smartcontractkit/chainlink-data-streams/llo/reportcodec"
	"github.com/smartcontractkit/chainlink-data-streams/llo/reportcodec/evm"
	"github.com/smartcontractkit/chainlink-data-streams/rpc"
)

var (
	promTransmitQueueInsertErrorCount = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "mercurytransmitter",
		Name:      "transmit_queue_insert_error_count",
		Help:      "Running count of DB errors when trying to insert an item into the queue DB",
	},
		[]string{"donID", "serverURL"},
	)
	promTransmitQueuePushErrorCount = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "mercurytransmitter",
		Name:      "transmit_queue_push_error_count",
		Help:      "Running count of DB errors when trying to push an item onto the queue",
	},
		[]string{"donID", "serverURL"},
	)
	promTransmitServerErrorCount = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "mercurytransmitter",
		Name:      "transmit_server_error_count",
		Help:      "Number of errored transmissions that failed due to an error returned by the mercury server",
	},
		[]string{"donID", "serverURL", "code"},
	)
	promTransmitConcurrentTransmitGauge = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "llo",
		Subsystem: "mercurytransmitter",
		Name:      "concurrent_transmit_gauge",
		Help:      "Gauge that measures the number of transmit threads currently waiting on a remote transmit call. You may wish to alert if this exceeds some number for a given period of time, or if it ever reaches its max.",
	},
		[]string{"donID", "serverURL"},
	)
)

type ReportPacker interface {
	Pack(digest types.ConfigDigest, seqNr uint64, report ocr2types.Report, sigs []ocr2types.AttributedOnchainSignature) ([]byte, error)
}

// DefaultTransmitTimeout is used when the configured transmit timeout is
// non-positive, which would otherwise produce an already-expired context and
// spin the transmit loop.
const DefaultTransmitTimeout = 1 * time.Second

func clampTransmitTimeout(lggr logger.SugaredLogger, d time.Duration) time.Duration {
	if d <= 0 {
		lggr.Warnw("TransmitTimeout is non-positive; falling back to default", "configured", d, "default", DefaultTransmitTimeout)
		return DefaultTransmitTimeout
	}
	return d
}

// A server handles the queue for a given mercury server

type server struct {
	lggr           logger.SugaredLogger
	verboseLogging bool

	transmitTimeout time.Duration

	c  rpc.Client
	pm *persistenceManager
	q  TransmitQueue

	url string

	evmPremiumLegacyPacker ReportPacker
	evmStreamlinedPacker   ReportPacker
	jsonPacker             ReportPacker

	transmitSuccessCount            prometheus.Counter
	transmitDuplicateCount          prometheus.Counter
	transmitConnectionErrorCount    prometheus.Counter
	transmitEncodeErrorCount        prometheus.Counter
	transmitQueueInsertErrorCount   prometheus.Counter
	transmitQueuePushErrorCount     prometheus.Counter
	transmitConcurrentTransmitGauge prometheus.Gauge

	transmitThreadBusyCount         atomic.Int32
	consecutiveTransmitErrorCount   int
	consecutiveTransmitUniqueErrors map[string]struct{}
	consecutiveTransmitErrorMu      sync.Mutex

	batch                      batchSettings
	transmitBatchRejectedCount prometheus.Counter
	// batchPopMu lets one transmit loop at a time fill a batch, so a burst of
	// reports is not spread thinly over every waiting loop.
	batchPopMu sync.Mutex
	// batchClock is the monotonic reference for batchUnsupportedUntil.
	batchClock time.Time
	// batchUnsupportedUntil holds the batchClock offset in nanoseconds until
	// which single reports are sent, after the server answered a batch with
	// Unimplemented. Zero means batches are sent.
	batchUnsupportedUntil atomic.Int64
}

type QueueConfig interface {
	ReaperMaxAge() time.Duration
	TransmitQueueMaxSize() uint32
	TransmitTimeout() time.Duration
}

func newServer(lggr logger.Logger, verboseLogging bool, cfg QueueConfig, client rpc.Client, orm ORM, serverURL string) *server {
	pm := NewPersistenceManager(lggr, orm, serverURL, int(cfg.TransmitQueueMaxSize()), FlushDeletesFrequency, PruneFrequency, cfg.ReaperMaxAge())
	donIDStr := strconv.FormatUint(uint64(pm.DonID()), 10)
	var codecLggr logger.Logger
	if verboseLogging {
		codecLggr = lggr
	} else {
		codecLggr = logger.Nop()
	}

	s := &server{
		logger.Sugared(lggr),
		verboseLogging,
		clampTransmitTimeout(logger.Sugared(lggr), cfg.TransmitTimeout()),
		client,
		pm,
		NewTransmitQueue(lggr, serverURL, int(cfg.TransmitQueueMaxSize()), pm),
		serverURL,
		evm.NewReportCodecPremiumLegacy(codecLggr, pm.DonID()),
		evm.NewReportCodecStreamlined(codecLggr),
		reportcodec.JSONReportCodec{},
		promTransmitSuccessCount.WithLabelValues(donIDStr, serverURL),
		promTransmitDuplicateCount.WithLabelValues(donIDStr, serverURL),
		promTransmitConnectionErrorCount.WithLabelValues(donIDStr, serverURL),
		promTransmitEncodeErrorCount.WithLabelValues(donIDStr, serverURL),
		promTransmitQueueInsertErrorCount.WithLabelValues(donIDStr, serverURL),
		promTransmitQueuePushErrorCount.WithLabelValues(donIDStr, serverURL),
		promTransmitConcurrentTransmitGauge.WithLabelValues(donIDStr, serverURL),
		atomic.Int32{},
		0,
		make(map[string]struct{}),
		sync.Mutex{},
		newBatchSettings(logger.Sugared(lggr), cfg, client),
		promTransmitBatchRejectedCount.WithLabelValues(donIDStr, serverURL),
		sync.Mutex{},
		time.Now(),
		atomic.Int64{},
	}

	return s
}

func (s *server) HealthReport() map[string]error {
	report := map[string]error{}
	services.CopyHealth(report, s.c.HealthReport())
	services.CopyHealth(report, s.q.HealthReport())
	return report
}

func (s *server) transmitThreadBusyCountInc() {
	val := s.transmitThreadBusyCount.Add(1)
	s.transmitConcurrentTransmitGauge.Set(float64(val))
}
func (s *server) transmitThreadBusyCountDec() {
	val := s.transmitThreadBusyCount.Add(-1)
	s.transmitConcurrentTransmitGauge.Set(float64(val))
}

func (s *server) spawnTransmitLoops(stopCh services.StopChan, wg *sync.WaitGroup, donID uint32, n int) {
	donIDStr := strconv.FormatUint(uint64(donID), 10)
	wg.Add(n)
	for range n {
		go s.spawnTransmitLoop(stopCh, wg, donIDStr)
	}
}

func (s *server) spawnTransmitLoop(stopCh services.StopChan, wg *sync.WaitGroup, donIDStr string) {
	defer wg.Done()
	s.transmitConcurrentTransmitGauge.Set(0) // initial set to populate metric

	// Exponential backoff with very short retry interval (since latency is a priority)
	// 5ms, 10ms, 20ms, 40ms etc
	b := backoff.Backoff{
		Min:    5 * time.Millisecond,
		Max:    1 * time.Second,
		Factor: 2,
		Jitter: true,
	}
	ctx, cancel := stopCh.NewCtx()
	defer cancel()
	cont := true
	for cont {
		if s.batching() {
			cont = s.transmitBatchOnce(ctx, stopCh, &b, donIDStr)
			continue
		}
		cont = func() bool {
			t := s.q.BlockingPop()
			if t == nil {
				// queue was closed
				return false
			}
			if t.Report.Info.ReportFormat == llotypes.ReportFormatCapabilityTrigger {
				// `capability_trigger` reports are Data Feeds product specific and aren't sent to the Mercury servers
				s.pm.AsyncDelete(t.Hash())
				return true
			}

			s.transmitThreadBusyCountInc()
			defer s.transmitThreadBusyCountDec()
			return s.afterSend(stopCh, &b, s.transmitSingle(ctx, donIDStr, t))
		}()
	}
}

// sendOutcome is what a transmit loop does after a send.
type sendOutcome int

const (
	// sendDone means every report was handled.
	sendDone sendOutcome = iota
	// sendRetry means the reports went back on the queue after a transport
	// error. The loop waits a backoff before the next pop.
	sendRetry
	// sendDeferred means the reports went back on the queue because batching
	// turned off. The loop pops again at once.
	sendDeferred
	// sendExit means the transmitter is closing or the queue is closed.
	sendExit
)

// afterSend resets or waits out the backoff per o. It returns false when the
// loop should exit.
func (s *server) afterSend(stopCh services.StopChan, b *backoff.Backoff, o sendOutcome) bool {
	switch o {
	case sendExit:
		return false
	case sendRetry:
		// Wait a backoff duration before pulling the most recent transmission
		// the heap
		select {
		case <-time.After(b.Duration()):
			return true
		case <-stopCh:
			return false
		}
	case sendDone:
		b.Reset()
	}
	return true
}

// transmitSingle sends t with a unary Transmit and handles the result.
func (s *server) transmitSingle(ctx context.Context, donIDStr string, t *Transmission) sendOutcome {
	req, res, err := func(ctx context.Context) (*rpc.TransmitRequest, *rpc.TransmitResponse, error) {
		ctx, cancelFn := context.WithTimeout(ctx, utils.WithJitter(s.transmitTimeout))
		defer cancelFn()
		return s.transmit(ctx, t)
	}(ctx)

	if ctx.Err() != nil {
		// only canceled on transmitter close so we can exit
		return sendExit
	}

	// With would encode the fields on every send, report and signatures
	// included. A success only logs at debug, so the fields go to each log
	// call instead.
	hash := t.Hash()
	fields := transmissionFields(t, hash, req, res)
	if errors.Is(err, errEncode) {
		s.transmitEncodeErrorCount.Inc()
		s.lggr.Errorw("Transmit report failed; dropping report that cannot be encoded", slices.Concat(fields, []any{"err", err})...)
		s.pm.AsyncDelete(hash)
		return sendDone
	} else if err != nil {
		s.transmitConnectionErrorCount.Inc()
		s.rateLimitedLogError("Transmit report failed", err.Error(), fields)
		if ok := s.q.Push(t); !ok {
			s.lggr.Error("Failed to push report to transmit queue; queue is closed")
			return sendExit
		}
		return sendRetry
	}

	s.handleResponse(fields, donIDStr, res)
	s.pm.AsyncDelete(hash)
	return sendDone
}

// handleResponse records the server's result for one report. The server has
// received the report either way, so no result is retried. Only transport
// errors are.
func (s *server) handleResponse(fields []any, donIDStr string, res *rpc.TransmitResponse) {
	if res.Error == "" {
		s.transmitSuccessCount.Inc()
		s.resetConsecutiveTransmitFailures()
		s.lggr.Debugw("Transmit report success", fields...)
		return
	}
	switch res.Code {
	case DuplicateReport:
		s.transmitSuccessCount.Inc()
		s.transmitDuplicateCount.Inc()
		s.resetConsecutiveTransmitFailures()
		s.lggr.Debugw("Transmit report success; duplicate report", fields...)
	default:
		promTransmitServerErrorCount.WithLabelValues(donIDStr, s.url, strconv.FormatInt(int64(res.Code), 10)).Inc()
		s.rateLimitedLogError("Transmit report failed; mercury server returned error", fmt.Sprintf("mercury server returned error: %q, statusCode: %d", res.Error, res.Code), fields)
	}
}

// hexHash formats a transmission hash only when a log line is written.
type hexHash [32]byte

func (h hexHash) String() string { return hex.EncodeToString(h[:]) }

// transmissionFields returns the log fields that describe one transmission.
// req and res may be nil. Log calls that add fields copy the slice with
// slices.Concat, so callers can log the same fields more than once.
func transmissionFields(t *Transmission, hash [32]byte, req *rpc.TransmitRequest, res *rpc.TransmitResponse) []any {
	fields := make([]any, 0, 10)
	fields = append(fields, "transmission", t, "response", res, "transmissionHash", hexHash(hash))
	if req != nil {
		fields = append(fields, "req.Payload", req.Payload, "req.ReportFormat", req.ReportFormat)
	}
	return fields
}

// rateLimitedLogError logs the first 10 consecutive errors with fields. After
// that it logs a summary every 100 errors up to 10k, then every 10k. A summary
// counts the errors since the previous line and carries no transmission
// fields, since those errors span many reports.
func (s *server) rateLimitedLogError(msg string, err string, fields []any) {
	cnt := s.incConsecutiveTransmitErrorCount(err)
	if cnt <= 10 {
		s.lggr.Errorw(msg, slices.Concat(fields, []any{"nErrs", 1, "err", err})...)
		return
	}
	var n int
	switch {
	case cnt == 100:
		n = 90
	case cnt <= 10_000 && cnt%100 == 0:
		n = 100
	case cnt%10_000 == 0:
		n = 10_000
	default:
		return
	}
	s.lggr.Errorw(fmt.Sprintf("%s (%d failures)", msg, n), "nErrs", n, "uniqueErrors", s.uniqueTransmitErrors())
}

// maxConsecutiveTransmitUniqueErrors bounds the unique error set tracked between
// successful transmits. Servers may return errors carrying per-request unique
// data (request IDs, timestamps), which would otherwise grow the set without
// bound for as long as transmits keep failing.
const maxConsecutiveTransmitUniqueErrors = 100

func (s *server) incConsecutiveTransmitErrorCount(errStr string) int {
	s.consecutiveTransmitErrorMu.Lock()
	defer s.consecutiveTransmitErrorMu.Unlock()
	s.consecutiveTransmitErrorCount++
	if _, ok := s.consecutiveTransmitUniqueErrors[errStr]; !ok && len(s.consecutiveTransmitUniqueErrors) < maxConsecutiveTransmitUniqueErrors {
		s.consecutiveTransmitUniqueErrors[errStr] = struct{}{}
	}
	return s.consecutiveTransmitErrorCount
}

func (s *server) uniqueTransmitErrors() []string {
	s.consecutiveTransmitErrorMu.Lock()
	defer s.consecutiveTransmitErrorMu.Unlock()
	return slices.Sorted(maps.Keys(s.consecutiveTransmitUniqueErrors))
}

func (s *server) resetConsecutiveTransmitFailures() {
	s.consecutiveTransmitErrorMu.Lock()
	defer s.consecutiveTransmitErrorMu.Unlock()
	if s.consecutiveTransmitErrorCount == 0 {
		return
	}
	s.consecutiveTransmitErrorCount = 0
	clear(s.consecutiveTransmitUniqueErrors)
}

// errEncode marks a transmission that this build can never pack. Retrying it
// cannot succeed, so the transmit loop drops it.
var errEncode = errors.New("encode failed")

func (s *server) transmit(ctx context.Context, t *Transmission) (*rpc.TransmitRequest, *rpc.TransmitResponse, error) {
	req, err := s.pack(t)
	if err != nil {
		return nil, nil, err
	}
	resp, err := s.c.Transmit(ctx, req)
	return req, resp, err
}

// pack encodes t as the request a server receives. A transmission this build
// can never pack fails with errEncode.
func (s *server) pack(t *Transmission) (*rpc.TransmitRequest, error) {
	var payload []byte
	var err error

	switch t.Report.Info.ReportFormat {
	case llotypes.ReportFormatJSON:
		payload, err = s.jsonPacker.Pack(t.ConfigDigest, t.SeqNr, t.Report.Report, t.Sigs)
	case llotypes.ReportFormatEVMPremiumLegacy, llotypes.ReportFormatEVMABIEncodeUnpacked, llotypes.ReportFormatEVMABIEncodeUnpackedExpr:
		payload, err = s.evmPremiumLegacyPacker.Pack(t.ConfigDigest, t.SeqNr, t.Report.Report, t.Sigs)
	case llotypes.ReportFormatEVMStreamlined:
		payload, err = s.evmStreamlinedPacker.Pack(t.ConfigDigest, t.SeqNr, t.Report.Report, t.Sigs)
	default:
		return nil, fmt.Errorf("Transmit failed; %w: don't know how to Pack unsupported report format: %q", errEncode, t.Report.Info.ReportFormat)
	}

	if err != nil {
		return nil, fmt.Errorf("Transmit: %w; %w", errEncode, err)
	}

	return &rpc.TransmitRequest{
		Payload:      payload,
		ReportFormat: uint32(t.Report.Info.ReportFormat),
	}, nil
}
