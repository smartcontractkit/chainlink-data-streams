package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// BatchClient sends many reports in one call. A Client built by NewClient
// implements it.
type BatchClient interface {
	TransmitBatch(ctx context.Context, reqs []*TransmitRequest, encoding BatchEncoding) (*TransmitBatchResponse, error)
}

var (
	_ BatchClient = (*client)(nil)

	promTransmitBatchCount = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "transmitter",
		Name:      "grpc_transmit_batch_count",
		Help:      "Number of batch transmits sent to the server",
	},
		[]string{"server_url", "status"},
	)
	promTransmitBatchDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "llo",
		Subsystem: "transmitter",
		Name:      "grpc_transmit_batch_duration_ms",
		Help:      "Duration of successful batch transmit requests in milliseconds",
		Buckets:   []float64{25, 50, 100, 250, 500, 750, 1000},
	},
		[]string{"server_url"},
	)
	promTransmitBatchReports = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "llo",
		Subsystem: "transmitter",
		Name:      "grpc_transmit_batch_reports",
		Help:      "Reports per batch transmit",
		Buckets:   []float64{1, 2, 5, 10, 25, 50, 100, 250, 500},
	},
		[]string{"server_url"},
	)
	promTransmitBatchUncompressedBytes = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "llo",
		Subsystem: "transmitter",
		Name:      "grpc_transmit_batch_uncompressed_bytes",
		Help:      "Serialized size of a report batch before compression",
		Buckets:   prometheus.ExponentialBuckets(1024, 2, 12),
	},
		[]string{"server_url"},
	)
	promTransmitBatchCompressedBytes = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "llo",
		Subsystem: "transmitter",
		Name:      "grpc_transmit_batch_compressed_bytes",
		Help:      "Size of a report batch as sent, after compression",
		Buckets:   prometheus.ExponentialBuckets(1024, 2, 12),
	},
		[]string{"server_url", "encoding"},
	)
)

// zstdEncoder is shared by every client. EncodeAll is safe for concurrent use.
var zstdEncoder = mustZstdEncoder()

const (
	// zstdWindowSize matches the default batch limit. Each pooled encoder keeps
	// a history buffer sized from the window for the life of the process, so
	// the default 8MB window costs 16MB per encoder.
	zstdWindowSize = 1 << 20
	// zstdEncoders limits the pooled encoders. EncodeAll waits for a free one.
	zstdEncoders = 4
)

func mustZstdEncoder() *zstd.Encoder {
	enc, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithWindowSize(zstdWindowSize),
		zstd.WithEncoderConcurrency(min(zstdEncoders, runtime.GOMAXPROCS(0))),
	)
	if err != nil {
		panic(err)
	}
	return enc
}

// EncodeReportBatch serializes reqs as a ReportBatch and compresses it per
// encoding.
func EncodeReportBatch(reqs []*TransmitRequest, encoding BatchEncoding) (*TransmitBatchRequest, error) {
	raw, err := proto.Marshal(&ReportBatch{Reports: reqs})
	if err != nil {
		return nil, fmt.Errorf("marshal report batch: %w", err)
	}
	if uint64(len(raw)) > math.MaxUint32 {
		return nil, fmt.Errorf("report batch of %d bytes is too large", len(raw))
	}
	req := &TransmitBatchRequest{Encoding: encoding, UncompressedSize: uint32(len(raw))} //nolint:gosec // checked above
	switch encoding {
	case BatchEncoding_BATCH_ENCODING_NONE:
		req.Batch = raw
	case BatchEncoding_BATCH_ENCODING_ZSTD:
		req.Batch = zstdEncoder.EncodeAll(raw, make([]byte, 0, len(raw)/2))
	default:
		return nil, fmt.Errorf("unknown batch encoding %s", encoding)
	}
	return req, nil
}

// DecodeReportBatch reverses EncodeReportBatch. It rejects a batch whose
// declared or decoded size is above maxBytes before inflating past it, and a
// batch of more than maxReports reports before building any of them. It
// builds a zstd decoder per call. A server on a hot path can keep its own
// decoder with the same limits.
func DecodeReportBatch(req *TransmitBatchRequest, maxBytes, maxReports int) (*ReportBatch, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("report batch limit %d must be positive", maxBytes)
	}
	if maxReports <= 0 {
		return nil, fmt.Errorf("report batch report limit %d must be positive", maxReports)
	}
	if int64(req.UncompressedSize) > int64(maxBytes) {
		return nil, fmt.Errorf("report batch of %d bytes is above the limit of %d", req.UncompressedSize, maxBytes)
	}
	var raw []byte
	switch req.Encoding {
	case BatchEncoding_BATCH_ENCODING_NONE:
		raw = req.Batch
	case BatchEncoding_BATCH_ENCODING_ZSTD:
		dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(uint64(maxBytes)), zstd.WithDecoderConcurrency(1)) //nolint:gosec // maxBytes is a positive limit
		if err != nil {
			return nil, fmt.Errorf("zstd decoder: %w", err)
		}
		defer dec.Close()
		raw, err = dec.DecodeAll(req.Batch, make([]byte, 0, req.UncompressedSize))
		if err != nil {
			return nil, fmt.Errorf("zstd decode: %w", err)
		}
	default:
		return nil, fmt.Errorf("unknown batch encoding %s", req.Encoding)
	}
	if len(raw) != int(req.UncompressedSize) {
		return nil, fmt.Errorf("report batch is %d bytes, declared %d", len(raw), req.UncompressedSize)
	}
	if err := checkReportCount(raw, maxReports); err != nil {
		return nil, err
	}
	batch := &ReportBatch{}
	if err := proto.Unmarshal(raw, batch); err != nil {
		return nil, fmt.Errorf("unmarshal report batch: %w", err)
	}
	return batch, nil
}

// checkReportCount walks the serialized ReportBatch in raw and fails once it
// holds more than maxReports reports.
func checkReportCount(raw []byte, maxReports int) error {
	n := 0
	for len(raw) > 0 {
		num, typ, l := protowire.ConsumeTag(raw)
		if l < 0 {
			return fmt.Errorf("unmarshal report batch: %w", protowire.ParseError(l))
		}
		raw = raw[l:]
		l = protowire.ConsumeFieldValue(num, typ, raw)
		if l < 0 {
			return fmt.Errorf("unmarshal report batch: %w", protowire.ParseError(l))
		}
		raw = raw[l:]
		if num == reportBatchReportsField {
			if n++; n > maxReports {
				return fmt.Errorf("report batch has more than the limit of %d reports", maxReports)
			}
		}
	}
	return nil
}

// reportBatchReportsField is the field number of ReportBatch.reports.
const reportBatchReportsField = 1

func (c *client) TransmitBatch(ctx context.Context, reqs []*TransmitRequest, encoding BatchEncoding) (resp *TransmitBatchResponse, err error) {
	if len(reqs) == 0 {
		return nil, errors.New("empty report batch")
	}
	startTime := time.Now()
	req, err := EncodeReportBatch(reqs, encoding)
	if err != nil {
		return nil, err
	}
	err = c.eng.IfStarted(func() error {
		// This is a self-identified client ID
		// It is not cryptographically verified
		transmitCtx := metadata.AppendToOutgoingContext(ctx, "client_public_key", c.clientPubKeyHex)
		resp, err = c.batchClient.TransmitBatch(transmitCtx, req)
		return err
	})

	if err == nil {
		promTransmitBatchDuration.WithLabelValues(c.serverURL).Observe(float64(time.Since(startTime).Milliseconds()))
		promTransmitBatchReports.WithLabelValues(c.serverURL).Observe(float64(len(reqs)))
		promTransmitBatchUncompressedBytes.WithLabelValues(c.serverURL).Observe(float64(req.UncompressedSize))
		promTransmitBatchCompressedBytes.WithLabelValues(c.serverURL, encoding.String()).Observe(float64(len(req.Batch)))
	}
	promTransmitBatchCount.WithLabelValues(c.serverURL, status.Code(err).String()).Inc()
	return
}
