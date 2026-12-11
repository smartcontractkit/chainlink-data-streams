package dataengine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
	"github.com/smartcontractkit/chainlink-data-streams/llo/reportcodec/evm"
	"github.com/smartcontractkit/chainlink-data-streams/rpc"
)

func Test_server_transmit_EVMMerkle(t *testing.T) {
	var got *rpc.TransmitRequest
	s := &server{
		evmMerklePacker: evm.ReportCodecEVMMerkle{},
		c: &MockGRPCClient{TransmitF: func(_ context.Context, in *rpc.TransmitRequest) (*rpc.TransmitResponse, error) {
			got = in
			return &rpc.TransmitResponse{}, nil
		}},
	}

	bundle := &protocol.LLOMerkleBundleProto{
		Family: uint32(llotypes.ReportFormatEVMMerkle),
		Leaves: []*protocol.LLOMerkleLeafProto{
			{ChannelID: 1, ReportFormat: uint32(llotypes.ReportFormatEVMABIEncodeUnpacked), Report: []byte("one")},
			{ChannelID: 2, ReportFormat: uint32(llotypes.ReportFormatEVMStreamlined), Report: []byte("two")},
		},
	}
	reports, err := protocol.ExpandMerkleBundle(bundle)
	require.NoError(t, err)
	report, err := protocol.EncodeMerkleReport(reports[1])
	require.NoError(t, err)

	transmission := &Transmission{
		ConfigDigest: types.ConfigDigest{1},
		SeqNr:        7,
		Report: ocr3types.ReportWithInfo[llotypes.ReportInfo]{
			Report: report,
			Info:   llotypes.ReportInfo{LifeCycleStage: protocol.LifeCycleStageProduction, ReportFormat: llotypes.ReportFormatEVMMerkle},
		},
		Sigs: []types.AttributedOnchainSignature{{Signature: make([]byte, 65), Signer: 1}},
	}
	_, _, err = s.transmit(t.Context(), transmission)
	require.NoError(t, err)

	require.NotNil(t, got)
	assert.Equal(t, uint32(llotypes.ReportFormatEVMMerkle), got.ReportFormat)
	want, err := evm.ReportCodecEVMMerkle{}.Pack(transmission.ConfigDigest, transmission.SeqNr, report, transmission.Sigs)
	require.NoError(t, err)
	assert.Equal(t, want, got.Payload)
}

func Test_transmitter_TransmitBatch(t *testing.T) {
	mt := &transmitter{
		lggr:        logger.Sugared(logger.Test(t)),
		servers:     map[string]*server{"a": {}, "b": {}},
		commitCh:    make(chan []*Transmission, 2),
		commitSem:   semaphore.NewWeighted(4),
		commitLimit: 4,
	}

	reports := make([]ocr3types.ReportWithInfo[llotypes.ReportInfo], 3)
	for i := range reports {
		reports[i] = ocr3types.ReportWithInfo[llotypes.ReportInfo]{
			Report: []byte{byte(i)},
			Info:   llotypes.ReportInfo{ReportFormat: llotypes.ReportFormatEVMMerkle},
		}
	}

	require.EqualError(t, mt.TransmitBatch(t.Context(), types.ConfigDigest{1}, 7, reports, nil), "transmitter is not started")

	require.NoError(t, mt.StartOnce("LLOMercuryTransmitter", func() error { return nil }))
	require.NoError(t, mt.TransmitBatch(t.Context(), types.ConfigDigest{1}, 7, reports, nil))

	// One send carries every report for every server.
	require.Len(t, mt.commitCh, 1)
	batch := <-mt.commitCh
	require.Len(t, batch, len(reports)*len(mt.servers))
	perServer := map[string]int{}
	for _, tr := range batch {
		perServer[tr.ServerURL]++
		assert.Equal(t, uint64(7), tr.SeqNr)
	}
	assert.Equal(t, map[string]int{"a": 3, "b": 3}, perServer)

	// The batch of 6 transmissions is above the limit of 4 and holds all of
	// it, so the next batch waits until the context is done.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	require.ErrorContains(t, mt.TransmitBatch(ctx, types.ConfigDigest{1}, 7, reports, nil), "failed to add transmission batch to commit channel")
	assert.Empty(t, mt.commitCh)

	// Releasing the weight, as the commit loop does after transmit, admits
	// the next batch.
	mt.commitSem.Release(mt.commitWeight(len(batch)))
	require.NoError(t, mt.TransmitBatch(t.Context(), types.ConfigDigest{1}, 7, reports, nil))
	require.Len(t, mt.commitCh, 1)
}

func Test_server_transmitLoop_dropsUnencodable(t *testing.T) {
	transmit := make(chan *rpc.TransmitRequest, 1)
	c := &MockGRPCClient{TransmitF: func(_ context.Context, in *rpc.TransmitRequest) (*rpc.TransmitResponse, error) {
		transmit <- in
		return &rpc.TransmitResponse{}, nil
	}}
	s := newServer(logger.Test(t), false, mockCfg{}, c, &insertRecorderORM{}, sURL)
	q := newMockQ()
	s.q = q
	encodeErrors := counterValue(t, s.transmitEncodeErrorCount)

	stopCh := make(chan struct{})
	wg := &sync.WaitGroup{}
	wg.Add(1)
	go s.spawnTransmitLoop(stopCh, wg, "0")
	defer func() {
		close(stopCh)
		q.Close()
		wg.Wait()
	}()

	unencodable := makeValidTransmission()
	unencodable.Report.Info.ReportFormat = llotypes.ReportFormatEVMMerkle
	unencodable.Report.Report = []byte("not a merkle report")
	q.Push(unencodable)
	valid := makeValidTransmission()
	q.Push(valid)

	// The loop drops the unencodable report instead of pushing it back, so
	// the queue is empty once the valid report goes out.
	select {
	case req := <-transmit:
		assert.Equal(t, uint32(valid.Report.Info.ReportFormat), req.ReportFormat)
	case <-time.After(tests.WaitTimeout(t)):
		t.Fatal("expected the valid report to be sent")
	}
	assert.Empty(t, q.ch)
	assert.InDelta(t, encodeErrors+1, counterValue(t, s.transmitEncodeErrorCount), 0)
}

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	var m dto.Metric
	require.NoError(t, c.Write(&m))
	return m.GetCounter().GetValue()
}
