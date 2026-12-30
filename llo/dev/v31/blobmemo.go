package llo

import (
	"sync"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"

	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
)

// maxMemoizedPayloadBytes bounds the decompressed bytes one round's memo
// may hold across all of its entries.The budget is a small multiple of what
// one observation may carry, which covers honest traffic while keeping the
// worst case independent of N.
const maxMemoizedPayloadBytes = 4 * maxObservationDecompressedBytes

// maxMemoizedPayloads bounds the entry count, which the byte budget alone does
// not: an empty payload costs no bytes. No round can legitimately reference more
// handles than every oracle naming the most it is allowed.
const maxMemoizedPayloads = ocrtypes.MaxOracles * maxObservationBlobHandles

// blobPayloadCache memoizes the stream values decoded from blob payloads within
// one sequence number. ValidateObservation and StateTransition decode the same
// observations in the same round, and every FetchBlob re-verifies the blob's
// certificate and re-reads its payload before the plugin decompresses and
// unmarshals it again, so the second decode is entirely repeated work.
//
// Entries are keyed by the marshaled blob handle and scoped to a single
// sequence number. That scope is what keeps the memo consistent with the blob
// transport, which refuses a handle that has expired as of the round's sequence
// number: a hit can never resurrect a blob the round itself would have
// rejected. What one round can hold is bounded by what its observations may
// reference, at most maxObservationBlobHandles handles per observation, each
// contributing at most maxObservationDecompressedBytes, and the whole map is
// dropped when the sequence number advances.
//
// Decoded stream values are treated as immutable. An observation that cites
// one blob shares the memoized map, so nothing may write to an observation's
// stream values after decode. An observation that cites several blobs merges
// them into a copy.
//
// The memo enforces its own budget (maxMemoizedPayloadBytes) and simply declines
// to store beyond it. Declining is safe because memoization is an optimization,
// and a miss decodes and costs exactly what a hit would have.
//
// Only one sequence number is held at a time, the highest seen. libocr runs a
// node's rounds in order: StateTransition for one round returns before the
// node commits it and starts the next. Calls for two sequence numbers overlap
// only through stragglers, such as a background call from an epoch that was
// abandoned, which libocr cancels but does not wait for. A straggler gets an
// inert handle that misses on every get and drops every put, so it runs
// without the memo and never evicts the current round's entries. Decoding
// stays bound by the observation decompression budget in
// fetchBlobsAndDecodeObservation, not the memo.
type blobPayloadCache struct {
	// Tests disable typed decoding to compare both aggregation paths.
	typed bool
	mu    sync.Mutex
	seqNr uint64
	// bytes is the sum of entries' sizes, tracked so the budget does not have
	// to walk the map on every write.
	bytes   int
	entries map[string]blobPayloadEntry
}

// blobPayloadEntry is one memoized blob payload. size is the decompressed byte
// count, memoized alongside the values because it is charged against the
// observation's decompression budget: a hit must consume exactly what the
// original decode consumed, or the same observation would decode differently on
// a hit than on a miss.
type blobPayloadEntry struct {
	values protocol.StreamValues
	// cols holds the values instead when the blob was decoded to columns (see
	// decodeColumnarBlobPayloadAs). values is then nil.
	cols *decimalColumns
	size int
	// cycleStartSeqNr and observedTimestampNanos are the blob's own, see
	// LLOBlobPayloadProto.
	cycleStartSeqNr        uint64
	observedTimestampNanos uint64
}

// streamValues returns the entry's values as a map, building it from the
// columns of a typed entry.
func (e blobPayloadEntry) streamValues() protocol.StreamValues {
	if e.cols != nil {
		return e.cols.streamValues()
	}
	return e.values
}

func newBlobPayloadCache() *blobPayloadCache {
	return &blobPayloadCache{typed: true}
}

// round returns the memo scoped to seqNr, discarding whatever was held for an
// earlier one. A seqNr below the one held gets an inert handle and leaves the
// entries alone, so a straggler cannot evict the current round. Returns nil
// for a nil cache, which disables memoization.
func (c *blobPayloadCache) round(seqNr uint64) *roundBlobPayloads {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if seqNr < c.seqNr {
		return &roundBlobPayloads{cache: c, seqNr: seqNr}
	}
	if c.seqNr != seqNr || c.entries == nil {
		c.seqNr = seqNr
		c.entries = make(map[string]blobPayloadEntry)
		c.bytes = 0
	}
	return &roundBlobPayloads{cache: c, seqNr: seqNr}
}

// roundBlobPayloads is a handle on the memo for one sequence number. Reads and
// writes through a handle whose round has been superseded are dropped, so a
// round can never see another round's payloads.
type roundBlobPayloads struct {
	cache *blobPayloadCache
	seqNr uint64
}

// typed reports whether blobs decode to columns where they can. A nil
// handle decodes to maps.
func (r *roundBlobPayloads) typed() bool {
	return r != nil && r.cache.typed
}

func (r *roundBlobPayloads) get(handle []byte) (blobPayloadEntry, bool) {
	if r == nil {
		return blobPayloadEntry{}, false
	}
	r.cache.mu.Lock()
	defer r.cache.mu.Unlock()
	if r.cache.seqNr != r.seqNr {
		return blobPayloadEntry{}, false
	}
	entry, ok := r.cache.entries[string(handle)]
	return entry, ok
}

// put memoizes entry and reports whether it stored it.
func (r *roundBlobPayloads) put(handle []byte, entry blobPayloadEntry) bool {
	if r == nil {
		return false
	}
	r.cache.mu.Lock()
	defer r.cache.mu.Unlock()
	if r.cache.seqNr != r.seqNr {
		return false
	}
	key := string(handle)
	prev, replacing := r.cache.entries[key]
	if !replacing && len(r.cache.entries) >= maxMemoizedPayloads {
		return false
	}
	bytes := r.cache.bytes + entry.size
	if replacing {
		bytes -= prev.size
	}
	if bytes > maxMemoizedPayloadBytes {
		return false
	}
	r.cache.entries[key] = entry
	r.cache.bytes = bytes
	return true
}
