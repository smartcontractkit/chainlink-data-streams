package llo

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sync"

	"golang.org/x/exp/maps"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	protocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// voteVerdicts caches checkChannelVote by committed generation and vote.
// This key is sufficient while the plugin's report codecs are fixed.
// Eviction only forces another check.
type voteVerdicts struct {
	mu      sync.Mutex
	entries map[voteVerdictKey]error
	order   []voteVerdictKey
}

type voteVerdictKey struct {
	channelStateSeqNr uint64
	vote              [sha256.Size]byte
}

// voteVerdictsRetained covers the distinct votes of a few rounds of a DON
// whose oracles disagree, while bounding what a peer can make this node keep.
const voteVerdictsRetained = 64

func newVoteVerdicts() *voteVerdicts {
	return &voteVerdicts{entries: make(map[voteVerdictKey]error, voteVerdictsRetained)}
}

// get returns the verdict for key, if it is remembered. A nil *voteVerdicts
// remembers nothing.
func (v *voteVerdicts) get(key voteVerdictKey) (error, bool) { //nolint:revive // the verdict is the value, not a failure of get
	if v == nil {
		return nil, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	err, ok := v.entries[key]
	return err, ok
}

func (v *voteVerdicts) put(key voteVerdictKey, err error) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.entries[key]; ok {
		return
	}
	if len(v.order) >= voteVerdictsRetained {
		delete(v.entries, v.order[0])
		v.order = v.order[1:]
	}
	v.entries[key] = err
	v.order = append(v.order, key)
}

// voteVerdictKeyFor hashes the channel vote in a canonical form, with channel
// IDs sorted, so a vote hashes the same whatever order its maps had on the
// wire. Every field ChannelDefinition.Equals compares is written, the variable
// ones length-prefixed, so two votes share a key only if they are the same
// vote. Opts already in canonical form are written packed, which is a third of
// the bytes to hash for an EVM ABI channel. Others are written as they are,
// under another tag: opts that pack but are not canonical, which only a faulty
// oracle sends, must not share a key, or a verdict on them could be served for
// the canonical vote.
func voteVerdictKeyFor(channelStateSeqNr uint64, removals map[llotypes.ChannelID]struct{}, updates llotypes.ChannelDefinitions) voteVerdictKey {
	h := sha256.New()
	ids := maps.Keys(removals)
	slices.Sort(ids)
	b := binary.BigEndian.AppendUint64(nil, uint64(len(ids)))
	for _, id := range ids {
		b = binary.BigEndian.AppendUint32(b, id)
	}
	ids = maps.Keys(updates)
	slices.Sort(ids)
	b = binary.BigEndian.AppendUint64(b, uint64(len(ids)))
	h.Write(b)
	for _, id := range ids {
		h.Write(appendVoteKeyEntry(b[:0], id, updates[id]))
	}
	key := voteVerdictKey{channelStateSeqNr: channelStateSeqNr}
	h.Sum(key.vote[:0])
	return key
}

const (
	voteKeyOptsAsIs   = 0
	voteKeyOptsPacked = 1
)

func appendVoteKeyEntry(b []byte, id llotypes.ChannelID, cd llotypes.ChannelDefinition) []byte {
	b = binary.BigEndian.AppendUint32(b, id)
	b = binary.BigEndian.AppendUint32(b, uint32(cd.ReportFormat))
	b = binary.BigEndian.AppendUint32(b, cd.Source)
	var flags byte
	if cd.Tombstone {
		flags |= 1
	}
	if cd.DisableNilStreamValues {
		flags |= 2
	}
	b = append(b, flags)
	b = binary.AppendUvarint(b, uint64(len(cd.SigningScheme)))
	b = append(b, cd.SigningScheme...)
	b = binary.AppendUvarint(b, uint64(len(cd.Streams)))
	for _, s := range cd.Streams {
		b = binary.BigEndian.AppendUint32(b, s.StreamID)
		b = binary.BigEndian.AppendUint32(b, uint32(s.Aggregator))
	}
	opts, tag := []byte(cd.Opts), byte(voteKeyOptsAsIs)
	if packed, ok := protocol.PackOpts(cd.ReportFormat, cd.Opts); ok && bytes.Equal(protocol.CanonicalOpts(cd.ReportFormat, cd.Opts), cd.Opts) {
		opts, tag = packed, voteKeyOptsPacked
	}
	b = append(b, tag)
	b = binary.AppendUvarint(b, uint64(len(opts)))
	return append(b, opts...)
}
