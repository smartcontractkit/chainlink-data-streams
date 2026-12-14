package rpc

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services/servicetest"
	"github.com/smartcontractkit/chainlink-data-streams/rpc/mtls"
)

func testReports(n int) []*TransmitRequest {
	reqs := make([]*TransmitRequest, n)
	for i := range reqs {
		// Reports in a batch share most of their bytes, as real ones do.
		payload := append(bytes.Repeat([]byte{0xab}, 200), fmt.Appendf(nil, "report %d", i)...)
		reqs[i] = &TransmitRequest{Payload: payload, ReportFormat: 4}
	}
	return reqs
}

func Test_ReportBatch_EncodeDecode(t *testing.T) {
	reqs := testReports(50)
	raw, err := proto.Marshal(&ReportBatch{Reports: reqs})
	require.NoError(t, err)

	for _, encoding := range []BatchEncoding{BatchEncoding_BATCH_ENCODING_NONE, BatchEncoding_BATCH_ENCODING_ZSTD} {
		t.Run(encoding.String(), func(t *testing.T) {
			req, err := EncodeReportBatch(reqs, encoding)
			require.NoError(t, err)
			assert.Equal(t, encoding, req.Encoding)
			assert.Equal(t, uint32(len(raw)), req.UncompressedSize) //nolint:gosec // test sizes
			if encoding == BatchEncoding_BATCH_ENCODING_ZSTD {
				assert.Less(t, len(req.Batch), len(raw)/4)
			} else {
				assert.Equal(t, raw, req.Batch)
			}

			batch, err := DecodeReportBatch(req, len(raw), len(reqs))
			require.NoError(t, err)
			require.Len(t, batch.Reports, len(reqs))
			for i := range reqs {
				assert.True(t, proto.Equal(reqs[i], batch.Reports[i]))
			}
		})
	}

	t.Run("declared size above the limit", func(t *testing.T) {
		req, err := EncodeReportBatch(reqs, BatchEncoding_BATCH_ENCODING_ZSTD)
		require.NoError(t, err)
		_, err = DecodeReportBatch(req, len(raw)-1, len(reqs))
		require.EqualError(t, err, fmt.Sprintf("report batch of %d bytes is above the limit of %d", len(raw), len(raw)-1))
	})

	t.Run("declared size below the decoded size", func(t *testing.T) {
		req, err := EncodeReportBatch(reqs, BatchEncoding_BATCH_ENCODING_ZSTD)
		require.NoError(t, err)
		req.UncompressedSize = 10
		_, err = DecodeReportBatch(req, len(raw), len(reqs))
		require.EqualError(t, err, fmt.Sprintf("report batch is %d bytes, declared 10", len(raw)))
	})

	t.Run("decoded size above the limit", func(t *testing.T) {
		// A lying header passes the first check, the decoder limit stops it.
		big, err := EncodeReportBatch(testReports(5000), BatchEncoding_BATCH_ENCODING_ZSTD)
		require.NoError(t, err)
		big.UncompressedSize = 1024
		_, err = DecodeReportBatch(big, 1024, 5000)
		require.ErrorContains(t, err, "zstd decode")
	})

	t.Run("report count above the limit", func(t *testing.T) {
		// Empty entries cost two bytes each, so the byte limit alone lets a
		// small batch expand into many reports.
		empty, err := EncodeReportBatch(make([]*TransmitRequest, 1000), BatchEncoding_BATCH_ENCODING_ZSTD)
		require.NoError(t, err)
		_, err = DecodeReportBatch(empty, 1<<20, 999)
		require.EqualError(t, err, "report batch has more than the limit of 999 reports")
		batch, err := DecodeReportBatch(empty, 1<<20, 1000)
		require.NoError(t, err)
		assert.Len(t, batch.Reports, 1000)
	})

	t.Run("unknown encoding", func(t *testing.T) {
		_, err := EncodeReportBatch(reqs, BatchEncoding(7))
		require.EqualError(t, err, "unknown batch encoding 7")
		_, err = DecodeReportBatch(&TransmitBatchRequest{Encoding: 7}, 1024, 1)
		require.EqualError(t, err, "unknown batch encoding 7")
	})
}

func Test_Client_TransmitBatch(t *testing.T) {
	clientPrivKey := ed25519.NewKeyFromSeed(randomBytes(t, 32))
	serverPrivKey := ed25519.NewKeyFromSeed(randomBytes(t, 32))
	clientPubKeys := []ed25519.PublicKey{clientPrivKey.Public().(ed25519.PublicKey)}

	newClient := func(t *testing.T, serverURL string) Client {
		c := NewClient(ClientOpts{
			Logger:       logger.Test(t),
			ClientSigner: clientPrivKey,
			ServerPubKey: serverPrivKey.Public().(ed25519.PublicKey),
			ServerURL:    serverURL,
		})
		servicetest.Run(t, c)
		return c
	}

	t.Run("sends a compressed batch and returns one result per report", func(t *testing.T) {
		srv := &batchServer{received: make(chan *ReportBatch, 1), md: make(chan metadata.MD, 1)}
		c := newClient(t, startBatchServer(t, serverPrivKey, clientPubKeys, srv))

		reqs := testReports(3)
		resp, err := c.(BatchClient).TransmitBatch(t.Context(), reqs, BatchEncoding_BATCH_ENCODING_ZSTD)
		require.NoError(t, err)
		require.Len(t, resp.Results, 3)
		for i, r := range resp.Results {
			assert.Equal(t, int32(i), r.Code) //nolint:gosec // test sizes
		}

		batch := <-srv.received
		require.Len(t, batch.Reports, 3)
		for i := range reqs {
			assert.True(t, proto.Equal(reqs[i], batch.Reports[i]))
		}
		md := <-srv.md
		require.Len(t, md["client_public_key"], 1)
		assert.Equal(t, hex.EncodeToString(clientPubKeys[0]), md["client_public_key"][0])
	})

	t.Run("a server without BatchTransmitter answers Unimplemented", func(t *testing.T) {
		srv := newMercuryServer(t, serverPrivKey, make(chan packet, 1))
		c := newClient(t, srv.start(t, clientPubKeys))

		_, err := c.(BatchClient).TransmitBatch(t.Context(), testReports(1), BatchEncoding_BATCH_ENCODING_ZSTD)
		assert.Equal(t, codes.Unimplemented, status.Code(err))
	})

	t.Run("an empty batch is not sent", func(t *testing.T) {
		c := newClient(t, "127.0.0.1:1")
		_, err := c.(BatchClient).TransmitBatch(t.Context(), nil, BatchEncoding_BATCH_ENCODING_ZSTD)
		require.EqualError(t, err, "empty report batch")
	})
}

type batchServer struct {
	UnimplementedBatchTransmitterServer
	received chan *ReportBatch
	md       chan metadata.MD
}

func (srv *batchServer) TransmitBatch(ctx context.Context, req *TransmitBatchRequest) (*TransmitBatchResponse, error) {
	batch, err := DecodeReportBatch(req, 4<<20, 1000)
	if err != nil {
		return &TransmitBatchResponse{Code: 1, Error: err.Error()}, nil
	}
	md, _ := metadata.FromIncomingContext(ctx)
	srv.md <- md
	srv.received <- batch
	resp := &TransmitBatchResponse{}
	for i := range batch.Reports {
		resp.Results = append(resp.Results, &TransmitResponse{Code: int32(i)}) //nolint:gosec // test sizes
	}
	return resp, nil
}

func startBatchServer(t *testing.T, privKey ed25519.PrivateKey, clientPubKeys []ed25519.PublicKey, srv BatchTransmitterServer) string {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	sMtls, err := mtls.NewTransportCredentials(privKey, clientPubKeys)
	require.NoError(t, err)
	s := grpc.NewServer(grpc.Creds(sMtls))
	RegisterBatchTransmitterServer(s, srv)
	go func() {
		s.Serve(lis) //nolint:errcheck // don't care about errors in tests
	}()
	t.Cleanup(s.Stop)
	return lis.Addr().String()
}
