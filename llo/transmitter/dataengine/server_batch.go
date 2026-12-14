package dataengine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jpillora/backoff"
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

// batching reports whether the next transmit should be a batch.
func (s *server) batching() bool {
	return s.batch.enabled && time.Now().UnixNano() >= s.batchUnsupportedUntil.Load()
}

// batchEntrySize is the bytes req adds to a serialized ReportBatch.
func batchEntrySize(req *rpc.TransmitRequest) int {
	n := proto.Size(req)
	return protowire.SizeTag(1) + protowire.SizeBytes(n)
}

// transmitBatchOnce pops up to maxReports transmissions, sends the ones that
// pack within maxBytes in one TransmitBatch and handles every result. It
// returns false when the loop should exit.
func (s *server) transmitBatchOnce(ctx context.Context, stopCh services.StopChan, b *backoff.Backoff, donIDStr string) bool {
	ts := s.q.BlockingPopN(s.batch.maxReports, s.batch.linger)
	if ts == nil {
		// queue was closed
		return false
	}

	s.transmitThreadBusyCountInc()
	defer s.transmitThreadBusyCountDec()

	sent := make([]*Transmission, 0, len(ts))
	reqs := make([]*rpc.TransmitRequest, 0, len(ts))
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
			s.lggr.Errorw("Transmit report failed; dropping report that cannot be encoded", "transmission", t, "err", err)
			s.pm.AsyncDelete(t.Hash())
			continue
		}
		entry := batchEntrySize(req)
		if len(reqs) > 0 && size+entry > s.batch.maxBytes {
			// The rest waits for the next batch.
			for _, rest := range ts[i:] {
				if ok := s.q.Push(rest); !ok {
					s.lggr.Error("Failed to push report to transmit queue; queue is closed")
					return false
				}
			}
			break
		}
		sent = append(sent, t)
		reqs = append(reqs, req)
		size += entry
	}
	if len(reqs) == 0 {
		return true
	}

	res, err := func(ctx context.Context) (*rpc.TransmitBatchResponse, error) {
		ctx, cancelFn := context.WithTimeout(ctx, utils.WithJitter(s.transmitTimeout))
		defer cancelFn()
		return s.batch.client.TransmitBatch(ctx, reqs, s.batch.encoding)
	}(ctx)
	if ctx.Err() != nil {
		// only canceled on transmitter close so we can exit
		return false
	}
	if err == nil {
		err = batchResponseError(res, len(reqs))
	}

	if status.Code(err) == codes.Unimplemented {
		s.batchUnsupportedUntil.Store(time.Now().Add(batchProbeInterval).UnixNano())
		s.lggr.Warnw("Server does not support TransmitBatch; transmitting single reports", "retryBatchIn", batchProbeInterval, "err", err)
		return s.pushBack(sent)
	}
	if err != nil {
		s.transmitConnectionErrorCount.Add(float64(len(sent)))
		s.rateLimitedLogError(s.lggr.With("reports", len(sent)), "Transmit batch failed", err.Error())
		if !s.pushBack(sent) {
			return false
		}
		// Wait a backoff duration before pulling the most recent transmissions
		select {
		case <-time.After(b.Duration()):
			return true
		case <-stopCh:
			return false
		}
	}

	b.Reset()
	for i, t := range sent {
		lggr := s.lggr.With("transmission", t, "response", res.Results[i], "transmissionHash", fmt.Sprintf("%x", t.Hash()))
		s.handleResponse(lggr, donIDStr, res.Results[i])
		s.pm.AsyncDelete(t.Hash())
	}
	return true
}

// batchResponseError returns an error when res does not carry one result per
// report, which fails the whole batch.
func batchResponseError(res *rpc.TransmitBatchResponse, n int) error {
	if res == nil {
		return errors.New("empty batch response")
	}
	if len(res.Results) == 0 && (res.Code != 0 || res.Error != "") {
		return fmt.Errorf("batch rejected: code %d: %s", res.Code, res.Error)
	}
	if len(res.Results) != n {
		return fmt.Errorf("batch response has %d results for %d reports", len(res.Results), n)
	}
	for _, r := range res.Results {
		if r == nil {
			return errors.New("batch response has a nil result")
		}
	}
	return nil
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
