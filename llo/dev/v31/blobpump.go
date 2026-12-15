package llo

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	"github.com/smartcontractkit/chainlink-data-streams/llo/datasource"
	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
)

// Defaults for the blob pump. See PluginFactoryParams for the overrides.
const (
	// defaultBlobBroadcastTimeout is the deadline of a BroadcastBlob call
	// unless configured. BroadcastBlob returns only once a quorum of peers has
	// fetched, stored and signed the blob, at least two network round trips.
	// Large on purpose: one slow broadcast usually means the next is
	// slow too and cancellation is ensured by the MaxStreamValueAgeRounds limit.
	defaultBlobBroadcastTimeout = 10 * time.Second
	// missStreakLogThreshold is how many consecutive rounds may find no usable
	// snapshot before the pump escalates from debug to error logging. A node
	// that never contributes stream values is a silent failure otherwise.
	missStreakLogThreshold = 5
	// blobFetchMarginRounds is how many rounds a blob outlives the last round
	// that may reference it. Seeders stop serving a blob once its expiry round
	// commits, so without a margin an honest peer that has not fetched it by
	// the time the last referencing round commits fails that round and falls
	// back to state sync.
	blobFetchMarginRounds = 3
	// perOracleUnexpiredBlobCount is the per-oracle unexpired blob budget
	// declared to libocr. Peers count a blob from its offer until libocr reaps
	// it, not until it expires. libocr learns the committed seqNr about once a
	// second and reaps after that, so a blob counts for its
	// MaxStreamValueAgeRounds + blobFetchMarginRounds rounds plus up to about
	// two seconds. At one blob per 50ms round that is about 50 blobs. A peer
	// rejects offers past the budget, which fails the broadcast.
	perOracleUnexpiredBlobCount = 64
	// pumpCloseTimeout is how long Close waits for an in-flight cycle to
	// unwind. Close cancels the cycle first, so the wait only matters for a
	// DataSource or broadcaster that ignores cancellation, and the cycle
	// deadlines do not apply to it.
	pumpCloseTimeout = 5 * time.Second
)

// pumpInput is the round context the pump needs, published by Observation.
type pumpInput struct {
	streams        []llotypes.StreamID
	seqNr          uint64
	lifeCycleStage llotypes.LifeCycleStage
}

// observable reports whether a cycle fed this input can produce a snapshot.
// An unset input (no round has published one yet), a round with nothing to
// observe, and a retired instance all park nothing by design.
func (in pumpInput) observable() bool {
	return in.seqNr != 0 && len(in.streams) > 0 && in.lifeCycleStage != protocol.LifeCycleStageRetired
}

// blobSnapshot is one completed pump cycle: stream values already serialized,
// broadcast as a blob, and reduced to the marshaled handle that goes on the
// wire.
type blobSnapshot struct {
	blobHandleBytes []byte
	// cycleStartSeqNr is the sequence number known when the cycle started. It
	// travels in the blob payload, where the state transition reads it to
	// judge the values' age.
	cycleStartSeqNr uint64
	// requestedStreams and observedStreams are how many streams the cycle was
	// asked for and how many the blob carries a value for (for logging).
	requestedStreams int
	observedStreams  int
}

// blobPump gathers stream observations off the OCR critical path and broadcasts
// them as blobs, parking the resulting handle for Observation to pick up.
//
// Cadence is consumption-driven: a cycle is kicked whenever Observation takes
// (or discards) a snapshot, so the pump rate tracks the round rate without
// needing to know deltaRound, and no blob is broadcast that no round asked for.
// Cycles are serial, so there is never more than one DataSource.Observe in
// flight. There is deliberately no idle watchdog: a snapshot's reuse horizon is
// counted in sequence numbers, so refreshing while no rounds are running would
// only pile up blobs.
//
// The latest parked snapshot is kept until a newer one parks, and may be
// referenced by several rounds: a cycle that runs longer than a round costs
// nothing while the previous snapshot is within its reuse horizon, instead of a
// round with no stream values. A newly parked snapshot always replaces the
// previous one, taken or not.
//
// The pump does not judge whether a snapshot's values are still fresh. That
// decision is the state transition's, taken from replicated data so every
// oracle keeps the same values (see freshness.go). Take checks one thing only:
// that the round is within the snapshot's reuse horizon.
type blobPump struct {
	blobPumpParams
	lggr logger.Logger

	trigger      chan struct{}
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	closeTimeout time.Duration

	inFlight   atomic.Bool
	missStreak atomic.Uint64
	metrics    blobPumpMetrics

	mu    sync.Mutex
	input pumpInput
	// latest is the newest parked snapshot, nil until the first cycle parks.
	// referenced records whether a round has already taken it.
	latest     *blobSnapshot
	referenced bool
	// cancelCycle cancels the cycle in flight, nil when none is. cycleHorizon
	// is the last round that can reference that cycle's values.
	cancelCycle  context.CancelCauseFunc
	cycleHorizon uint64

	// blobs is used only by the loop goroutine, which drops it on exit so that
	// a closed plugin's encoder can be collected.
	blobs blobEncoder
}

// errPastReuseHorizon is the cause a cycle is cancelled with once the rounds
// have moved past the last one that could reference its values.
var errPastReuseHorizon = errors.New("rounds moved past the reuse horizon of the values in flight")

// blobPumpParams is the pump's configuration, resolved by the factory.
type blobPumpParams struct {
	bbf            ocr3_1types.BlobBroadcastFetcher
	ds             DataSource
	configDigest   ocrtypes.ConfigDigest
	donID          uint32
	verboseLogging bool
	// observationTimeout is the deadline given to DataSource.Observe.
	observationTimeout time.Duration
	// broadcastTimeout is the deadline of a cycle's BroadcastBlob call.
	broadcastTimeout time.Duration
	// columnar selects the columnar blob codec over proto plus zstd.
	columnar bool
}

func newBlobPump(lggr logger.Logger, params blobPumpParams) *blobPump {
	ctx, cancel := context.WithCancel(context.Background())
	return &blobPump{
		blobPumpParams: params,
		lggr:           logger.Sugared(lggr).Named("BlobPump"),
		trigger:        make(chan struct{}, 1),
		ctx:            ctx,
		cancel:         cancel,
		metrics:        newBlobPumpMetrics(params.donID),
		closeTimeout:   pumpCloseTimeout,
	}
}

// enabled reports whether the pump can actually produce snapshots. Both
// dependencies come from the host: a nil BlobBroadcastFetcher (as passed by
// harnesses that run the plugin without blob transport) or a nil DataSource
// leaves the pump inert rather than panicking in the loop goroutine.
func (p *blobPump) enabled() bool { return p.bbf != nil && p.ds != nil }

// Start launches the pump loop. Safe to call once. A pump with no broadcaster or
// no data source starts no goroutine.
func (p *blobPump) Start() {
	if !p.enabled() {
		p.lggr.Warnw("Blob pump disabled; observations will carry no stream values", "hasBroadcaster", p.bbf != nil, "hasDataSource", p.ds != nil)
		return
	}
	p.wg.Add(1)
	go p.run()
}

// Close stops the pump and waits for any in-flight cycle to unwind, bounded by
// closeTimeout. Reports false when the cycle did not unwind, meaning its
// goroutine is still blocked in a DataSource or broadcaster call that ignored
// the cancelled context: abandon it rather than let it hang the caller's
// shutdown path.
func (p *blobPump) Close() bool {
	p.cancel()

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-time.After(p.closeTimeout):
		p.lggr.Errorw("Blob pump cycle did not unwind after context cancellation; abandoning goroutine",
			"closeTimeout", p.closeTimeout, "observationTimeout", p.observationTimeout, "broadcastTimeout", p.broadcastTimeout)
		return false
	}
}

// SetInput publishes the round context for subsequent cycles. Called from
// Observation before Take. It also cancels the cycle in flight once in reaches
// the last round of that cycle's reuse horizon. A snapshot that parks now is
// first taken by the next round, past the horizon, so finishing a slow
// broadcast would only keep the pump from a fresh read.
func (p *blobPump) SetInput(in pumpInput) {
	p.mu.Lock()
	p.input = in
	if p.cancelCycle != nil && in.seqNr >= p.cycleHorizon {
		p.cancelCycle(errPastReuseHorizon)
	}
	p.mu.Unlock()
}

// Take returns the latest parked snapshot if seqNr is within its reuse
// horizon, and always kicks the next cycle: kicking on a discard as well as on
// a hit is what stops a single unusable snapshot from stalling the pump
// forever. The second return value is the reason a snapshot was not returned,
// for logging.
//
// A snapshot stays offered until a newer one parks, so a round may take what
// an earlier round already took. Take never waits for a cycle in flight: the
// round reuses what is parked, and Observation never blocks on the pump.
func (p *blobPump) Take(seqNr uint64) (*blobSnapshot, string) {
	if !p.enabled() {
		return nil, "blob pump disabled"
	}

	defer p.kick()
	snap, reused := p.take()

	switch {
	case snap == nil && !p.observable():
		return nil, "nothing to observe this round"
	case snap == nil:
		p.miss()
		if p.inFlight.Load() {
			return nil, "cycle in flight"
		}
		return nil, "no snapshot parked"
	case !snap.isWithinReuseHorizon(seqNr):
		p.miss()
		return nil, fmt.Sprintf("snapshot is past the reuse horizon (cycleStartSeqNr=%d seqNr=%d maxAgeRounds=%d)", snap.cycleStartSeqNr, seqNr, MaxStreamValueAgeRounds)
	default:
		p.missStreak.Store(0)
		if reused {
			p.metrics.reuses.Inc()
		}
		return snap, ""
	}
}

// observable reports whether the published input can produce a snapshot.
func (p *blobPump) observable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.input.observable()
}

// take returns the latest parked snapshot and marks it referenced, reporting
// whether an earlier round had already referenced it.
func (p *blobPump) take() (snap *blobSnapshot, reused bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.latest == nil {
		return nil, false
	}
	reused = p.referenced
	p.referenced = true
	return p.latest, reused
}

// isWithinReuseHorizon reports whether a round at seqNr may reference the
// snapshot: at most MaxStreamValueAgeRounds after its cycle started, the
// oldest the state transition accepts by round count. The blob expires then
// (see broadcast).
func (s *blobSnapshot) isWithinReuseHorizon(seqNr uint64) bool {
	return seqNr >= s.cycleStartSeqNr && seqNr-s.cycleStartSeqNr <= MaxStreamValueAgeRounds
}

// park makes a snapshot the one Take offers. The newest snapshot always wins,
// whether or not a round took the previous one.
func (p *blobPump) park(snap *blobSnapshot) {
	p.mu.Lock()
	p.latest = snap
	p.referenced = false
	p.mu.Unlock()
}

// miss records a round that found no usable snapshot when one was expected.
// Sustained misses means this node is not contributing at all. Record misses
// and log when above missStreakLogThreshold.
func (p *blobPump) miss() {
	p.metrics.misses.Inc()
	if streak := p.missStreak.Add(1); streak >= missStreakLogThreshold && streak%missStreakLogThreshold == 0 {
		p.lggr.Errorw("Blob pump has found no usable snapshot for consecutive rounds; this node is contributing no stream values",
			"missStreak", streak, "misses", p.Misses(), "cycles", p.Cycles())
	}
}

// Misses reports how many rounds found no usable snapshot.
func (p *blobPump) Misses() uint64 { return p.metrics.misses.Load() }

// Cycles reports how many snapshots the pump has successfully parked.
func (p *blobPump) Cycles() uint64 { return p.metrics.cycles.Load() }

// Reuses reports how many rounds took a snapshot an earlier round had already
// taken.
func (p *blobPump) Reuses() uint64 { return p.metrics.reuses.Load() }

// Blob pump metrics. Node-local: they describe this node's contribution, not
// consensus. Misses climbing on one node is that node failing to contribute.
// Reuses climbing on every node is the data source lagging the round rate.
var (
	blobPumpCyclesMetric = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "blob_pump",
		Name:      "cycles_total",
		Help:      "Blob pump cycles that parked a snapshot.",
	}, []string{"donID"})
	blobPumpMissesMetric = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "blob_pump",
		Name:      "misses_total",
		Help:      "Rounds that found no usable snapshot and observed no stream values.",
	}, []string{"donID"})
	blobPumpReusesMetric = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "llo",
		Subsystem: "blob_pump",
		Name:      "reuses_total",
		Help:      "Rounds that referenced a snapshot an earlier round had already referenced.",
	}, []string{"donID"})
)

// pumpCounter is one pump counter kept readable in process: the prometheus
// child is per DON and shared across pump instances, so the pump's own count
// for logs and tests lives in the atomic. One Inc moves both.
type pumpCounter struct {
	n    atomic.Uint64
	prom prometheus.Counter
}

func (c *pumpCounter) Inc() {
	c.n.Add(1)
	c.prom.Inc()
}

func (c *pumpCounter) Load() uint64 { return c.n.Load() }

type blobPumpMetrics struct {
	cycles, misses, reuses pumpCounter
}

func newBlobPumpMetrics(donID uint32) blobPumpMetrics {
	don := strconv.FormatUint(uint64(donID), 10)
	return blobPumpMetrics{
		cycles: pumpCounter{prom: blobPumpCyclesMetric.WithLabelValues(don)},
		misses: pumpCounter{prom: blobPumpMissesMetric.WithLabelValues(don)},
		reuses: pumpCounter{prom: blobPumpReusesMetric.WithLabelValues(don)},
	}
}

func (p *blobPump) kick() {
	select {
	case p.trigger <- struct{}{}:
	default:
	}
}

func (p *blobPump) run() {
	defer p.wg.Done()
	defer func() { p.blobs = blobEncoder{} }()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-p.trigger:
		}
		p.safeCycle()
	}
}

// safeCycle isolates a pump cycle from panics. The pump runs on its own
// goroutine off the OCR critical path, so a panic in the DataSource (for
// example on a malformed observation input) would otherwise take down the
// whole process. A panicking cycle parks nothing, exactly like a failed one.
func (p *blobPump) safeCycle() {
	defer func() {
		if r := recover(); r != nil {
			p.lggr.Errorw("Blob pump cycle panicked; round will observe no stream values", "panic", r, "stacktrace", string(debug.Stack()))
		}
	}()
	p.cycle()
}

// cycle runs one observation and parks the result. A failed cycle parks
// nothing: the previous snapshot stays offered within its reuse horizon, and a
// round that finds none emits an observation without stream values.
func (p *blobPump) cycle() {
	if !p.enabled() {
		return
	}
	ctx, cancel := context.WithCancelCause(p.ctx)
	defer cancel(nil)

	// Read the input and register the cancel under one lock, so a SetInput
	// past the horizon either precedes the read or sees the cycle.
	p.mu.Lock()
	in := p.input
	if !in.observable() {
		p.mu.Unlock()
		return
	}
	p.cancelCycle, p.cycleHorizon = cancel, in.seqNr+MaxStreamValueAgeRounds
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.cancelCycle = nil
		p.mu.Unlock()
	}()

	p.inFlight.Store(true)
	defer p.inFlight.Store(false)

	snap, err := p.observeStreamValuesAndBroadcastBlob(ctx, in)
	if err != nil {
		if errors.Is(context.Cause(ctx), errPastReuseHorizon) {
			p.lggr.Debugw("Blob pump cycle abandoned; rounds moved past the reuse horizon of its values", "seqNr", in.seqNr, "err", err)
			return
		}
		p.lggr.Warnw("Blob pump cycle failed; round will observe no stream values", "err", err, "seqNr", in.seqNr, "streams", len(in.streams))
		return
	}

	p.metrics.cycles.Inc()
	p.park(snap)

	if p.verboseLogging {
		p.lggr.Debugw("Blob pump parked snapshot", "seqNr", in.seqNr, "cycleStartSeqNr", snap.cycleStartSeqNr, "requestedStreams", snap.requestedStreams, "observedStreams", snap.observedStreams, "handleBytes", len(snap.blobHandleBytes))
	}
}

func (p *blobPump) observeStreamValuesAndBroadcastBlob(ctx context.Context, in pumpInput) (*blobSnapshot, error) {
	sv := make(protocol.StreamValues, len(in.streams))
	for _, sid := range in.streams {
		sv[sid] = nil
	}

	observedAt := time.Now()
	opts := datasource.NewDSOpts(p.verboseLogging, in.seqNr, p.configDigest, observedAt, in.lifeCycleStage)
	if err := p.observe(ctx, sv, opts); err != nil {
		return nil, fmt.Errorf("DataSource.Observe error: %w", err)
	}
	// Stamped once Observe returns, the latest the values can have been read.
	// Peers cap it at the round's agreed timestamp.
	readAt := uint64(time.Now().UnixNano()) //nolint:gosec // G115 positive since 1970
	// Broadcast only the requested streams. Peers reject an observation over
	// MaxObservationStreamValuesLength, so unrequested keys from the
	// DataSource could void this node's whole contribution.
	if len(sv) > len(in.streams) {
		requested := make(protocol.StreamValues, len(in.streams))
		for _, sid := range in.streams {
			requested[sid] = sv[sid]
		}
		p.lggr.Warnw("DataSource returned unrequested streams; dropping them", "seqNr", in.seqNr, "requested", len(in.streams), "returned", len(sv))
		sv = requested
	}
	dropUnobservable(sv, p.lggr, in.seqNr)
	observed := 0
	for _, v := range sv {
		if v != nil {
			observed++
		}
	}

	encode, compress := marshalBlobPayloadProto, p.blobs.encodeProto
	if p.columnar {
		encode, compress = encodeColumnarBlobPayload, p.blobs.compressColumnar
	}
	payload, err := encode(sv, in.seqNr, readAt)
	if err != nil {
		return nil, err
	}
	if len(payload) == 0 {
		return nil, fmt.Errorf("no stream values observed for %d streams", len(in.streams))
	}
	if payload, err = compress(payload); err != nil {
		return nil, err
	}

	// The broadcast gets its own deadline. The data source scales its cache to
	// the observation timeout, and may spend all of it, so sharing that budget
	// would leave the broadcast too little time to collect a quorum.
	broadcastCtx, cancel := context.WithTimeout(ctx, p.broadcastTimeout)
	defer cancel()
	handle, err := p.broadcast(broadcastCtx, payload, in.seqNr)
	if err != nil {
		return nil, err
	}
	handleBytes, err := handle.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("marshal blob handle: %w", err)
	}

	return &blobSnapshot{
		blobHandleBytes:  handleBytes,
		cycleStartSeqNr:  in.seqNr,
		requestedStreams: len(in.streams),
		observedStreams:  observed,
	}, nil
}

// observe runs DataSource.Observe under the observation timeout.
func (p *blobPump) observe(ctx context.Context, sv protocol.StreamValues, opts datasource.DSOpts) error {
	ctx, cancel := context.WithTimeout(ctx, p.observationTimeout)
	defer cancel()
	return p.ds.Observe(ctx, sv, opts)
}

// broadcast hands the payload to the blob transport and returns the handle. A
// failed broadcast is not retried: libocr already re-offers and re-fetches
// missing chunks within one BroadcastBlob call. After a quota rejection the
// peers that accepted the offer already count the blob against this node's
// quota, and after a timeout a retry would resend older values while keeping
// the pump from a fresh read, which the next round kicks anyway.
//
// cycleStartSeqNr is the round the values were gathered for. The last round
// that may reference the blob is cycleStartSeqNr + MaxStreamValueAgeRounds.
// It expires blobFetchMarginRounds later, so a peer that is a few rounds
// behind can still fetch it. A peer further behind catches up through state
// sync, which needs no blob. Once the rounds reach the end of that horizon
// SetInput cancels ctx, so a cycle that reaches the broadcast late broadcasts
// nothing and a broadcast in progress ends.
func (p *blobPump) broadcast(ctx context.Context, payload []byte, cycleStartSeqNr uint64) (ocr3_1types.BlobHandle, error) {
	if ctx.Err() != nil {
		return ocr3_1types.BlobHandle{}, fmt.Errorf("not broadcasting: %w", context.Cause(ctx))
	}
	expiresAt := cycleStartSeqNr + MaxStreamValueAgeRounds + blobFetchMarginRounds
	handle, err := p.bbf.BroadcastBlob(ctx, payload, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: expiresAt})
	if err != nil {
		return ocr3_1types.BlobHandle{}, fmt.Errorf("BroadcastBlob error: %w", err)
	}
	return handle, nil
}

// dropUnobservable unsets every value peers would reject on decode, such as one
// over MaxDecimalCoefficientBits. Peers reject the whole observation on the
// first such value, so one bad value from the DataSource would otherwise void
// every other value this node contributes. checkObservable applies the
// receiver's decode rules, so both sides agree on what is dropped.
func dropUnobservable(sv protocol.StreamValues, lggr logger.Logger, seqNr uint64) {
	for id, v := range sv {
		if v == nil {
			continue
		}
		if err := checkObservable(v); err != nil {
			lggr.Warnw("Dropping stream value peers would reject", "streamID", id, "err", err, "seqNr", seqNr)
			sv[id] = nil
		}
	}
}

// checkObservable returns the error streamValueFromProtoAllowNil returns for v
// on a peer. A plain decimal skips the proto round trip and goes through
// protocol.CheckObservedDecimal, which holds the same rules the decode applies.
// Every other value takes the round trip.
func checkObservable(v protocol.StreamValue) error {
	if d, ok := v.(*protocol.Decimal); ok && d != nil {
		return protocol.CheckObservedDecimal(d.Decimal())
	}
	pb, err := protocol.StreamValueToProto(v)
	if err == nil {
		_, err = streamValueFromProtoAllowNil(pb)
	}
	return err
}

// marshalBlobPayloadProto serializes stream values, the seqNr the cycle that
// gathered them started in and the time Observe returned them into the blob
// payload proto, for blobEncoder.encodeProto to frame. Returns nil when
// nothing was observed.
func marshalBlobPayloadProto(sv protocol.StreamValues, cycleStartSeqNr, observedTimestampNanos uint64) ([]byte, error) {
	pb, err := streamValuesToProto(sv)
	if err != nil {
		return nil, err
	}
	if len(pb) == 0 {
		return nil, nil
	}

	raw, err := deterministicMarshal.Marshal(&protocol.LLOBlobPayloadProto{
		CycleStartSeqNr:              cycleStartSeqNr,
		StreamValues:                 pb,
		ObservedTimestampNanoseconds: observedTimestampNanos,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal stream values: %w", err)
	}
	return raw, nil
}
