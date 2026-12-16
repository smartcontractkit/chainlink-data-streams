package llo

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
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
// IDs sorted and each update in its deterministic proto encoding. A vote
// therefore hashes the same whatever order its maps had on the wire.
func voteVerdictKeyFor(channelStateSeqNr uint64, removals map[llotypes.ChannelID]struct{}, updates llotypes.ChannelDefinitions) (voteVerdictKey, error) {
	h := sha256.New()
	var buf [8]byte
	ids := maps.Keys(removals)
	slices.Sort(ids)
	binary.BigEndian.PutUint64(buf[:], uint64(len(ids)))
	h.Write(buf[:])
	for _, id := range ids {
		binary.BigEndian.PutUint32(buf[:4], id)
		h.Write(buf[:4])
	}
	ids = maps.Keys(updates)
	slices.Sort(ids)
	binary.BigEndian.PutUint64(buf[:], uint64(len(ids)))
	h.Write(buf[:])
	var b []byte
	for _, id := range ids {
		var err error
		b, err = deterministicMarshal.MarshalAppend(b[:0], protocol.ChannelDefinitionToProto(updates[id]))
		if err != nil {
			return voteVerdictKey{}, fmt.Errorf("marshal channel definition %d: %w", id, err)
		}
		binary.BigEndian.PutUint32(buf[:4], id)
		h.Write(buf[:4])
		binary.BigEndian.PutUint64(buf[:], uint64(len(b)))
		h.Write(buf[:])
		h.Write(b)
	}
	key := voteVerdictKey{channelStateSeqNr: channelStateSeqNr}
	h.Sum(key.vote[:0])
	return key, nil
}
