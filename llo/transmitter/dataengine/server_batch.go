package dataengine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jpillora/backoff"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils"

	"github.com/smartcontractkit/chainlink-data-streams/rpc"
)

// batchProbeInterval is how long a server that answered TransmitBatch with
// Unimplemented is sent single reports before batching is tried again.
const batchProbeInterval = time.Minute

var promTransmitBatchRejectedCount = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "llo",
	Subsystem: "mercurytransmitter",
	Name:      "transmit_batch_rejected_count",
	Help:      "Number of batches the server answered but did not accept as a whole. Each is sent again in halves.",
},
	[]string{"donID", "serverURL"},
)

// errBatchRejected marks a batch the server answered without one result per
// report. Sending the same batch again would fail the same way.
var errBatchRejected = errors.New("batch rejected")

// batchSettings is the resolved batching configuration of one server.
type batchSettings struct {
	enabled    bool
	maxReports int
	maxBytes   int
	linger     time.Duration
	encoding   rpc.BatchEncoding
	client     rpc.BatchClient
}

// newBatchSettings enables batching when cfg implements BatchConfig with
// TransmitBatchEnabled and client implements rpc.BatchClient.
func newBatchSettings(lggr logger.SugaredLogger, cfg any, client rpc.Client) batchSettings {
	bc, ok := cfg.(BatchConfig)
	if !ok || !bc.TransmitBatchEnabled() {
		return batchSettings{}
	}
	batchClient, ok := client.(rpc.BatchClient)
	if !ok {
		lggr.Warnw("TransmitBatchEnabled is set but the client cannot send batches; transmitting single reports")
		return batchSettings{}
	}
	s := batchSettings{
		enabled:    true,
		maxReports: int(bc.TransmitBatchMaxReports()),
		maxBytes:   int(bc.TransmitBatchMaxBytes()),
		linger:     max(bc.TransmitBatchLinger(), 0),
		encoding:   rpc.BatchEncoding_BATCH_ENCODING_ZSTD,
		client:     batchClient,
	}
	if s.maxReports <= 0 {
		s.maxReports = DefaultTransmitBatchMaxReports
	}
	if s.maxBytes <= 0 {
		s.maxBytes = DefaultTransmitBatchMaxBytes
	}
	switch c := bc.TransmitBatchCompression(); c {
	case "", "zstd":
	case "none":
		s.encoding = rpc.BatchEncoding_BATCH_ENCODING_NONE
	default:
		lggr.Warnw("Unknown TransmitBatchCompression; using zstd", "compression", c)
	}
	return s
}

// batching reports whether the next transmit should be a batch. Once the
// probe interval after an Unimplemented answer has passed, only the loop that
// wins the probe sends a batch. The others keep sending single reports until
// the probe is answered.
func (s *server) batching() bool {
	if !s.batch.enabled {
		return false
	}
	until := s.batchUnsupportedUntil.Load()
	if until == 0 {
		return true
	}
	now := s.batchNow()
	if now < until {
		return false
	}
	return s.batchUnsupportedUntil.CompareAndSwap(until, now+int64(batchProbeInterval))
}

// batchNow is the monotonic time since the server was built, in nanoseconds.
func (s *server) batchNow() int64 {
	return int64(time.Since(s.batchClock))
}

// batchEntrySize is the bytes req adds to a serialized ReportBatch.
func batchEntrySize(req *rpc.TransmitRequest) int {
	n := proto.Size(req)
	return protowire.SizeTag(1) + protowire.SizeBytes(n)
}

// transmitBatchOnce pops up to maxReports transmissions, sends the ones that
// pack within maxBytes in one TransmitBatch and handles every result. A report
// larger than maxBytes on its own is sent with a unary Transmit. It returns
// false when the loop should exit.
func (s *server) transmitBatchOnce(ctx context.Context, stopCh services.StopChan, b *backoff.Backoff, donIDStr string) bool {
	s.batchPopMu.Lock()
	ts := s.q.BlockingPopN(s.batch.maxReports, s.batch.linger)
	s.batchPopMu.Unlock()
	if ts == nil {
		// queue was closed
		return false
	}

	s.transmitThreadBusyCountInc()
	defer s.transmitThreadBusyCountDec()

	sent := make([]*Transmission, 0, len(ts))
	reqs := make([]*rpc.TransmitRequest, 0, len(ts))
	var single []*Transmission
	size := 0
	for i, t := range ts {
		if t.Report.Info.ReportFormat == llotypes.ReportFormatCapabilityTrigger {
			// `capability_trigger` reports are Data Feeds product specific and aren't sent to the Mercury servers
			s.pm.AsyncDelete(t.Hash())
			continue
		}
		req, err := s.pack(t)
		if err != nil {
			s.transmitEncodeErrorCount.Inc()
			hash := t.Hash()
			s.lggr.Errorw("Transmit report failed; dropping report that cannot be encoded", slices.Concat(transmissionFields(t, hash, nil, nil), []any{"err", err})...)
			s.pm.AsyncDelete(hash)
			continue
		}
		entry := batchEntrySize(req)
		if entry > s.batch.maxBytes {
			single = append(single, t)
			continue
		}
		if size+entry > s.batch.maxBytes {
			// The rest waits for the next batch.
			if !s.pushBack(ts[i:]) {
				return false
			}
			break
		}
		sent = append(sent, t)
		reqs = append(reqs, req)
		size += entry
	}

	o := sendDone
	if len(reqs) > 0 {
		o = s.sendBatch(ctx, donIDStr, sent, reqs)
	}
	for i, t := range single {
		if o != sendDone {
			o = s.pushBackAfter(o, single[i:])
			break
		}
		o = s.transmitSingle(ctx, donIDStr, t)
	}
	return s.afterSend(stopCh, b, o)
}

// sendBatch sends reqs in one TransmitBatch and handles the result for each
// transmission in sent. A batch the server rejects is sent again in halves.
func (s *server) sendBatch(ctx context.Context, donIDStr string, sent []*Transmission, reqs []*rpc.TransmitRequest) sendOutcome {
	res, err := func(ctx context.Context) (*rpc.TransmitBatchResponse, error) {
		ctx, cancelFn := context.WithTimeout(ctx, utils.WithJitter(s.transmitTimeout))
		defer cancelFn()
		return s.batch.client.TransmitBatch(ctx, reqs, s.batch.encoding)
	}(ctx)
	if ctx.Err() != nil {
		// only canceled on transmitter close so we can exit
		return sendExit
	}
	if err == nil {
		err = batchResponseError(res, len(reqs))
	}

	switch code := status.Code(err); {
	case code == codes.Unimplemented:
		// Warn once when batching turns off. Later probes log at debug.
		lggr := s.lggr.Debugw
		if s.batchUnsupportedUntil.Swap(s.batchNow()+int64(batchProbeInterval)) == 0 {
			lggr = s.lggr.Warnw
		}
		lggr("Server does not support TransmitBatch; transmitting single reports", "retryBatchIn", batchProbeInterval, "err", err)
		return s.pushBackAfter(sendDeferred, sent)
	case err == nil:
	case errors.Is(err, errBatchRejected), code == codes.InvalidArgument, code == codes.ResourceExhausted:
		// The server answered, so it supports batches, but resending this
		// batch as a whole would fail the same way.
		s.batchUnsupportedUntil.Store(0)
		s.transmitBatchRejectedCount.Inc()
		s.rateLimitedLogError("Transmit batch rejected; sending it again in halves", err.Error(), []any{"reports", len(sent)})
		return s.sendHalves(ctx, donIDStr, sent, reqs)
	default:
		s.transmitConnectionErrorCount.Add(float64(len(sent)))
		s.rateLimitedLogError("Transmit batch failed", err.Error(), []any{"reports", len(sent)})
		return s.pushBackAfter(sendRetry, sent)
	}

	s.batchUnsupportedUntil.Store(0)
	for i, t := range sent {
		hash := t.Hash()
		s.handleResponse(transmissionFields(t, hash, reqs[i], res.Results[i]), donIDStr, res.Results[i])
		s.pm.AsyncDelete(hash)
	}
	return sendDone
}

// sendHalves sends a rejected batch again as two halves, so a batch that is
// too large or holds one bad report still delivers the rest. When the first
// half does not finish, the second goes back on the queue.
func (s *server) sendHalves(ctx context.Context, donIDStr string, sent []*Transmission, reqs []*rpc.TransmitRequest) sendOutcome {
	if len(sent) == 1 {
		return s.transmitSingle(ctx, donIDStr, sent[0])
	}
	mid := len(sent) / 2
	if o := s.sendHalf(ctx, donIDStr, sent[:mid], reqs[:mid]); o != sendDone {
		return s.pushBackAfter(o, sent[mid:])
	}
	return s.sendHalf(ctx, donIDStr, sent[mid:], reqs[mid:])
}

// sendHalf sends one half of a rejected batch. A single report goes with a
// unary Transmit, since the server just rejected a batch.
func (s *server) sendHalf(ctx context.Context, donIDStr string, sent []*Transmission, reqs []*rpc.TransmitRequest) sendOutcome {
	if len(sent) == 1 {
		return s.transmitSingle(ctx, donIDStr, sent[0])
	}
	return s.sendBatch(ctx, donIDStr, sent, reqs)
}

// batchResponseError returns an error wrapping errBatchRejected when res does
// not carry one result per report.
func batchResponseError(res *rpc.TransmitBatchResponse, n int) error {
	if res == nil {
		return fmt.Errorf("%w: empty response", errBatchRejected)
	}
	if len(res.Results) == 0 && (res.Code != 0 || res.Error != "") {
		return fmt.Errorf("%w: code %d: %s", errBatchRejected, res.Code, res.Error)
	}
	if len(res.Results) != n {
		return fmt.Errorf("%w: %d results for %d reports", errBatchRejected, len(res.Results), n)
	}
	for _, r := range res.Results {
		if r == nil {
			return fmt.Errorf("%w: nil result", errBatchRejected)
		}
	}
	return nil
}

// pushBackAfter returns ts to the queue after a send ended with o, and returns
// o, or sendExit when the queue is closed. On sendExit the reports stay
// persisted for the next start, so nothing is pushed.
func (s *server) pushBackAfter(o sendOutcome, ts []*Transmission) sendOutcome {
	if o == sendExit || !s.pushBack(ts) {
		return sendExit
	}
	return o
}

// pushBack returns ts to the queue for a later attempt. It returns false when
// the queue is closed.
func (s *server) pushBack(ts []*Transmission) bool {
	for _, t := range ts {
		if ok := s.q.Push(t); !ok {
			s.lggr.Error("Failed to push report to transmit queue; queue is closed")
			return false
		}
	}
	return true
}
