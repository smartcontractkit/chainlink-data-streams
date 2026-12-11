package protocol

import (
	"crypto/sha256"
	"errors"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
)

const (
	// merkleBundleCacheLeaves limits the leaves of the bundles remembered,
	// summed over every LLO instance in the process. libocr verifies every
	// peer's signature over the same bundle and the transmitter expands it
	// after attestation, so a few recent rounds per instance are enough to
	// build each tree once. A tree takes about 64 bytes per leaf, so the
	// limit holds about 32 MB, as many as 32 full bundles or thousands of
	// small ones.
	merkleBundleCacheLeaves = 32 * MaxMerkleBundleLeaves
	// merkleBundleEntryLeaves is the cost of one cached bundle beyond its
	// leaves, in leaves, so many tiny bundles cannot grow the map unchecked.
	merkleBundleEntryLeaves = 4
)

var promMerkleBundleCacheMisses = promauto.NewCounter(prometheus.CounterOpts{
	Namespace: "llo",
	Subsystem: "merkle_bundle_cache",
	Name:      "misses_total",
	Help:      "Number of Merkle bundle loads that decoded the bundle and built its tree",
})

// MerkleBundle is the tree built over the leaves of a bundle. It does not keep
// the leaves, which are as large as the encoded bundle. Every caller in the
// process shares one MerkleBundle per bundle, so it is read only.
type MerkleBundle struct {
	family    llotypes.ReportFormat
	leafCount uint32
	root      MerkleHash

	tree merkleTree
}

// Family returns the signing family of the bundle.
func (m *MerkleBundle) Family() llotypes.ReportFormat { return m.family }

// LeafCount returns the number of leaves in the bundle.
func (m *MerkleBundle) LeafCount() uint32 { return m.leafCount }

// Root returns the root of the bundle tree.
func (m *MerkleBundle) Root() MerkleHash { return m.root }

// Expand returns one report per leaf of encoded, in leaf order, each with its
// proof to the bundle root. It decodes encoded again and reuses the tree, so
// encoded must be the bytes this MerkleBundle was loaded from.
func (m *MerkleBundle) Expand(encoded []byte) ([]*LLOMerkleReportProto, error) {
	bundle, err := DecodeMerkleBundle(encoded)
	if err != nil {
		return nil, err
	}
	if llotypes.ReportFormat(bundle.Family) != m.family || len(bundle.Leaves) != int(m.leafCount) {
		return nil, errors.New("bundle does not match the loaded merkle tree")
	}
	return expandMerkleBundle(bundle, m.tree), nil
}

// merkleBundleCache keeps the most recently built bundles, oldest first out,
// within a limit on their summed weight.
type merkleBundleCache struct {
	mu      sync.Mutex
	limit   int
	weight  int
	entries map[[32]byte]*MerkleBundle
	order   [][32]byte
}

func newMerkleBundleCache(limit int) *merkleBundleCache {
	return &merkleBundleCache{limit: limit, entries: make(map[[32]byte]*MerkleBundle)}
}

func merkleBundleWeight(m *MerkleBundle) int {
	return int(m.leafCount) + merkleBundleEntryLeaves
}

// load decodes the bundle and builds its tree, or returns the cached result
// when the same bytes were seen before.
func (c *merkleBundleCache) load(b []byte) (*MerkleBundle, error) {
	key := sha256.Sum256(b)
	c.mu.Lock()
	cached, ok := c.entries[key]
	c.mu.Unlock()
	if ok {
		return cached, nil
	}

	promMerkleBundleCacheMisses.Inc()
	bundle, err := DecodeMerkleBundle(b)
	if err != nil {
		return nil, err
	}
	tree, err := bundleTree(bundle)
	if err != nil {
		return nil, err
	}
	entry := &MerkleBundle{
		family:    llotypes.ReportFormat(bundle.Family),
		leafCount: uint32(len(bundle.Leaves)), //nolint:gosec // limited by MaxMerkleBundleLeaves on decode
		root:      tree.root(),
		tree:      tree,
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.entries[key]; ok {
		return existing, nil
	}
	w := merkleBundleWeight(entry)
	for len(c.order) > 0 && c.weight+w > c.limit {
		c.weight -= merkleBundleWeight(c.entries[c.order[0]])
		delete(c.entries, c.order[0])
		c.order = c.order[1:]
	}
	c.entries[key] = entry
	c.order = append(c.order, key)
	c.weight += w
	return entry, nil
}

var sharedMerkleBundles = newMerkleBundleCache(merkleBundleCacheLeaves)

// LoadMerkleBundle decodes a bundle and builds its tree. The tree is shared by
// the keyring, which signs the root, and the transmitter, which expands the
// attested bundle, so it is built once per bundle.
func LoadMerkleBundle(b []byte) (*MerkleBundle, error) {
	return sharedMerkleBundles.load(b)
}
