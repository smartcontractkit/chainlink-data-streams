package dataengine

import (
	"fmt"
	"time"

	"github.com/smartcontractkit/chainlink-common/pkg/types"
)

type MercuryTransmitterProtocol string

const (
	MercuryTransmitterProtocolWSRPC MercuryTransmitterProtocol = "wsrpc"
	MercuryTransmitterProtocolGRPC  MercuryTransmitterProtocol = "grpc"
)

func (m MercuryTransmitterProtocol) String() string {
	return string(m)
}

func (m *MercuryTransmitterProtocol) UnmarshalText(text []byte) error {
	switch string(text) {
	case "wsrpc":
		*m = MercuryTransmitterProtocolWSRPC
	case "grpc":
		*m = MercuryTransmitterProtocolGRPC
	default:
		return fmt.Errorf("unknown mercury transmitter protocol: %s", text)
	}
	return nil
}

type MercuryCache interface {
	LatestReportTTL() time.Duration
	MaxStaleAge() time.Duration
	LatestReportDeadline() time.Duration
}

type MercuryTLS interface {
	CertFile() string
}

type MercuryTransmitter interface {
	Protocol() MercuryTransmitterProtocol
	TransmitQueueMaxSize() uint32
	TransmitTimeout() time.Duration
	TransmitConcurrency() uint32
	ReaperFrequency() time.Duration
	ReaperMaxAge() time.Duration
}

// BatchConfig turns on batched transmission. A transmitter Config that also
// implements it sends reports with BatchTransmitter.TransmitBatch while
// TransmitBatchEnabled is true. Zero values fall back to the defaults below.
type BatchConfig interface {
	TransmitBatchEnabled() bool
	// TransmitBatchMaxReports limits the reports per batch.
	TransmitBatchMaxReports() uint32
	// TransmitBatchMaxBytes limits the serialized batch before compression. A
	// report above it on its own is sent with a unary Transmit.
	TransmitBatchMaxBytes() uint32
	// TransmitBatchLinger is the most a transmit loop waits to fill a batch
	// after its first report. Zero sends what is queued.
	TransmitBatchLinger() time.Duration
	// TransmitBatchCompression is "zstd" or "none".
	TransmitBatchCompression() string
}

const (
	DefaultTransmitBatchMaxReports = 100
	DefaultTransmitBatchMaxBytes   = 1 << 20
)

type Mercury interface {
	Credentials(credName string) *types.MercuryCredentials
	Cache() MercuryCache
	TLS() MercuryTLS
	Transmitter() MercuryTransmitter
	VerboseLogging() bool
}
