package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"

	"github.com/smartcontractkit/chainlink-data-streams/llo/ubig"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// Packed opts store a channel's opts as binary fields instead of JSON. Most of
// a JSON opts object is key names, quoting and hex: an EVM ABI channel's 360
// bytes pack into about 60. Only the encoding changes. Unpacking yields
// canonical JSON (see CanonicalOpts) that decodes to the same values, so
// everything that reads opts keeps reading JSON.
//
// A format packs only when the packer knows every field the opts set and the
// packed form unpacks to the same values. Anything else, including a field a
// newer codec adds, stays JSON. The packed form is a protobuf message
// (LLOEVMABIOptsProto), so a later field can be added to it the same way.

// PackOpts returns the packed form of opts, or false if the format has no
// packer or these opts do not pack. The result is shared: do not modify it.
func PackOpts(format llotypes.ReportFormat, opts []byte) ([]byte, bool) {
	e := packed(format, opts)
	return e.packed, e.packed != nil
}

// PackCanonicalOpts is PackOpts for opts already in canonical form: it returns
// false for opts that pack into another form than they read back as. The
// result is shared: do not modify it.
func PackCanonicalOpts(format llotypes.ReportFormat, opts []byte) ([]byte, bool) {
	e := packed(format, opts)
	if e.packed == nil || !bytes.Equal(e.canonical, opts) {
		return nil, false
	}
	return e.packed, true
}

// CanonicalOpts returns opts as they read back after being stored packed, or
// opts unchanged if they do not pack. The result may be shared: do not modify
// it.
func CanonicalOpts(format llotypes.ReportFormat, opts []byte) []byte {
	if e := packed(format, opts); e.packed != nil {
		return e.canonical
	}
	return opts
}

// StoredOptsSize is the size of the opts as stored: packed if they pack.
func StoredOptsSize(format llotypes.ReportFormat, opts []byte) int {
	if e := packed(format, opts); e.packed != nil {
		return len(e.packed)
	}
	return len(opts)
}

type packEntry struct {
	packed    []byte
	canonical []byte
}

func packed(format llotypes.ReportFormat, opts []byte) packEntry {
	if format != llotypes.ReportFormatEVMABIEncodeUnpacked || len(opts) == 0 {
		return packEntry{}
	}
	packMemo.Lock()
	e, ok := packMemo.m[string(opts)]
	packMemo.Unlock()
	if ok {
		return e
	}
	e = packEVMABIOpts(opts)
	packMemo.Lock()
	packMemo.put(string(opts), e)
	packMemo.Unlock()
	return e
}

// packMemo remembers what each opts packed into, with an empty entry for opts
// that do not pack, and what each packed form unpacked into. Opts are packed
// each time a record or vote holding them is encoded or measured, and every
// round when a node compares the definitions it wants with the committed ones;
// they are unpacked once per observation that votes for them. A pack costs a
// JSON decode and a check, an unpack a JSON encode. Entries depend on nothing
// but their key, so clearing a map when it is full costs redoing the work,
// never a wrong answer.
//
// Peers' votes add entries too, so each map is bounded in bytes as well as
// entries: opts of up to MaxChannelOptsBytes each would otherwise let the
// entry bound alone hold hundreds of MiB.
var packMemo = packMemoMaps{m: map[string]packEntry{}, unpacked: map[string][]byte{}}

type packMemoMaps struct {
	sync.Mutex
	m             map[string]packEntry
	mBytes        int
	unpacked      map[string][]byte
	unpackedBytes int
}

// maxPackMemoEntries holds the opts of two full definition sets.
const maxPackMemoEntries = 2 * MaxOutcomeChannelDefinitionsLength

// maxPackMemoBytes bounds the keys and values each map holds. Two full sets of
// three-stream EVM ABI channels, the common case, take about 3 MB.
const maxPackMemoBytes = 16 << 20

// put and putUnpacked keep an entry the map already holds: it is the same for
// the same key, and replacing it would count its bytes twice. A pack stores
// the canonical form as it unpacks it, and again under the key it packed,
// which is often the same string.
func (pm *packMemoMaps) put(opts string, e packEntry) {
	if _, ok := pm.m[opts]; ok {
		return
	}
	size := len(opts) + len(e.packed) + len(e.canonical)
	if size > maxPackMemoBytes {
		return
	}
	if len(pm.m) >= maxPackMemoEntries || pm.mBytes+size > maxPackMemoBytes {
		clear(pm.m)
		pm.mBytes = 0
	}
	pm.m[opts] = e
	pm.mBytes += size
}

func (pm *packMemoMaps) putUnpacked(packed string, canonical []byte) {
	if _, ok := pm.unpacked[packed]; ok {
		return
	}
	size := len(packed) + len(canonical)
	if size > maxPackMemoBytes {
		return
	}
	if len(pm.unpacked) >= maxPackMemoEntries || pm.unpackedBytes+size > maxPackMemoBytes {
		clear(pm.unpacked)
		pm.unpackedBytes = 0
	}
	pm.unpacked[packed] = canonical
	pm.unpackedBytes += size
}

func packEVMABIOpts(opts []byte) packEntry {
	var o evmABIOpts
	if err := decodeStrict(opts, &o); err != nil {
		return packEntry{}
	}
	packed, err := o.pack()
	if err != nil {
		return packEntry{}
	}
	// UnpackOpts refuses a packed form that its canonical JSON does not pack
	// back into, which would change a definition each time it is stored and
	// read back.
	canonical, err := UnpackOpts(llotypes.ReportFormatEVMABIEncodeUnpacked, packed)
	if err != nil {
		return packEntry{}
	}
	return packEntry{packed: packed, canonical: canonical}
}

// UnpackOpts returns the canonical JSON of packed opts. It refuses a packed
// form other than the one the canonical JSON packs into, such as a power of
// ten written out as bytes, so each value has one packed form and a vote
// decodes to what the voter would store. The result is shared: do not modify
// it.
func UnpackOpts(format llotypes.ReportFormat, packed []byte) ([]byte, error) {
	if format != llotypes.ReportFormatEVMABIEncodeUnpacked {
		return nil, fmt.Errorf("report format %s has no packed opts", format)
	}
	packMemo.Lock()
	canonical, ok := packMemo.unpacked[string(packed)]
	packMemo.Unlock()
	if ok {
		return canonical, nil
	}
	var o evmABIOpts
	if err := o.unpack(packed); err != nil {
		return nil, fmt.Errorf("unpack opts: %w", err)
	}
	canonical, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	var again evmABIOpts
	if err := decodeStrict(canonical, &again); err != nil {
		return nil, fmt.Errorf("unpack opts: canonical JSON does not decode: %w", err)
	}
	if repacked, err := again.pack(); err != nil || !bytes.Equal(repacked, packed) {
		return nil, errors.New("unpack opts: packed opts are not in canonical form")
	}
	packMemo.Lock()
	packMemo.putUnpacked(string(packed), canonical)
	// The canonical JSON packs into packed, as just checked, so packing it
	// later, to store or measure the definition, is a lookup. packed is the
	// caller's, so the memo keeps a copy.
	packMemo.put(string(canonical), packEntry{packed: bytes.Clone(packed), canonical: canonical})
	packMemo.Unlock()
	return canonical, nil
}

func decodeStrict(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	// More reports false before a closing bracket as well as at the end.
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}

// evmABIOpts mirrors the opts of ReportFormatEVMABIEncodeUnpacked
// (reportcodec/evm.ReportFormatEVMABIEncodeOpts), field for field and tag for
// tag. The ABI entries are the single-encoder form; an entry that is an array
// of encoders does not decode here, so those opts stay JSON.
type evmABIOpts struct {
	BaseUSDFee       decimal.Decimal `json:"baseUSDFee"`
	ExpirationWindow uint32          `json:"expirationWindow"`
	FeedID           common.Hash     `json:"feedID"`
	ABI              []evmABIEntry   `json:"abi"`
	TimeResolution   TimeResolution  `json:"TimeResolution,omitempty"`
	MaxReportRange   Duration        `json:"maxReportRange,omitempty"`
}

type evmABIEntry struct {
	Type               string            `json:"type"`
	Multiplier         *ubig.Big         `json:"multiplier"`
	Expression         string            `json:"expression,omitempty"`
	ExpressionStreamID llotypes.StreamID `json:"expressionStreamId,omitempty"`
}

// maxMultiplierBytes bounds a multiplier packed as bytes. Unpacking writes it
// out in decimal and parses that back, which takes time quadratic in its
// length. 256 bits hold the widest ABI type; opts with a larger multiplier
// stay JSON.
const maxMultiplierBytes = 32

// maxPackedABIEntries is the most ABI entries opts can hold and still fit in
// MaxChannelOptsBytes as canonical JSON, where the shortest entry,
// {"type":"","multiplier":null}, takes 30 bytes with its comma. Admission holds
// each definition an oracle votes for to that length, and an entry takes two
// bytes packed against some 30 of JSON to unpack and check.
const maxPackedABIEntries = MaxChannelOptsBytes / len(`{"type":"","multiplier":null},`)

// checkPackedEVMABIOpts refuses packed opts with more than maxPackedABIEntries
// ABI entries before proto.Unmarshal allocates them.
func checkPackedEVMABIOpts(b []byte) error {
	entries := 0
	for len(b) > 0 {
		num, typ, l := protowire.ConsumeTag(b)
		if l < 0 {
			return protowire.ParseError(l)
		}
		if num == 6 && typ == protowire.BytesType {
			if entries++; entries > maxPackedABIEntries {
				return fmt.Errorf("more than %d ABI entries", maxPackedABIEntries)
			}
		}
		n := protowire.ConsumeFieldValue(num, typ, b[l:])
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[l+n:]
	}
	return nil
}

// maxMultiplierPow10 keeps the expansion of a power of ten cheap: 10^77 is the
// largest that fits in 256 bits.
const maxMultiplierPow10 = 77

var bigTen = big.NewInt(10)

// pow10Exponent returns k if m is 10^k for k up to maxMultiplierPow10.
func pow10Exponent(m *big.Int) (byte, bool) {
	if m.Sign() <= 0 {
		return 0, false
	}
	var q, r big.Int
	q.Set(m)
	k := 0
	for ; k <= maxMultiplierPow10; k++ {
		if q.Cmp(big.NewInt(1)) == 0 {
			return byte(k), true
		}
		q.QuoRem(&q, bigTen, &r)
		if r.Sign() != 0 {
			return 0, false
		}
	}
	return 0, false
}

// pack returns the opts as an LLOEVMABIOptsProto.
func (o evmABIOpts) pack() ([]byte, error) {
	if o.MaxReportRange < 0 {
		return nil, errors.New("negative report range")
	}
	if feeChars(o.BaseUSDFee) > maxFeeChars {
		return nil, errors.New("fee too long")
	}
	pb := &LLOEVMABIOptsProto{
		FeedID:                    o.FeedID[:],
		ExpirationWindow:          o.ExpirationWindow,
		BaseUSDFee:                o.BaseUSDFee.String(),
		TimeResolution:            uint32(o.TimeResolution),
		MaxReportRangeNanoseconds: uint64(o.MaxReportRange),
		Abi:                       make([]*LLOEVMABIEntryProto, len(o.ABI)),
	}
	for i, e := range o.ABI {
		entry := &LLOEVMABIEntryProto{Type: e.Type, Expression: e.Expression, ExpressionStreamID: e.ExpressionStreamID}
		if e.Multiplier != nil {
			m := (*big.Int)(e.Multiplier)
			if m.Sign() < 0 {
				return nil, errors.New("negative multiplier")
			}
			if k, ok := pow10Exponent(m); ok {
				entry.Multiplier = &LLOEVMABIEntryProto_MultiplierPow10{MultiplierPow10: uint32(k)}
			} else {
				entry.Multiplier = &LLOEVMABIEntryProto_MultiplierBytes{MultiplierBytes: m.Bytes()}
			}
		}
		pb.Abi[i] = entry
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(pb)
}

func (o *evmABIOpts) unpack(b []byte) error {
	if err := checkPackedEVMABIOpts(b); err != nil {
		return err
	}
	var pb LLOEVMABIOptsProto
	if err := proto.Unmarshal(b, &pb); err != nil {
		return err
	}
	if len(pb.FeedID) != len(o.FeedID) {
		return fmt.Errorf("feed ID of %d bytes", len(pb.FeedID))
	}
	copy(o.FeedID[:], pb.FeedID)
	o.ExpirationWindow = pb.ExpirationWindow
	// pack writes the fee as its decimal string, which feeChars bounds, so a
	// longer one is refused below anyway. Parsing it first would take time
	// quadratic in its length.
	if len(pb.BaseUSDFee) > maxFeeChars {
		return fmt.Errorf("fee of %d characters", len(pb.BaseUSDFee))
	}
	fee, err := decimal.NewFromString(pb.BaseUSDFee)
	if err != nil {
		return fmt.Errorf("fee: %w", err)
	}
	if feeChars(fee) > maxFeeChars {
		return errors.New("fee too long")
	}
	o.BaseUSDFee = fee
	if pb.TimeResolution > uint32(ResolutionNanoseconds) {
		return fmt.Errorf("invalid time resolution %d", pb.TimeResolution)
	}
	o.TimeResolution = TimeResolution(pb.TimeResolution)
	if pb.MaxReportRangeNanoseconds > 1<<63-1 {
		return errors.New("report range out of range")
	}
	o.MaxReportRange = Duration(pb.MaxReportRangeNanoseconds)
	o.ABI = make([]evmABIEntry, len(pb.Abi))
	for i, entry := range pb.Abi {
		e := &o.ABI[i]
		e.Type = entry.Type
		e.Expression = entry.Expression
		e.ExpressionStreamID = entry.ExpressionStreamID
		switch m := entry.Multiplier.(type) {
		case *LLOEVMABIEntryProto_MultiplierPow10:
			if m.MultiplierPow10 > maxMultiplierPow10 {
				return fmt.Errorf("multiplier 10^%d out of range", m.MultiplierPow10)
			}
			e.Multiplier = (*ubig.Big)(new(big.Int).Exp(bigTen, big.NewInt(int64(m.MultiplierPow10)), nil))
		case *LLOEVMABIEntryProto_MultiplierBytes:
			if len(m.MultiplierBytes) > maxMultiplierBytes {
				return fmt.Errorf("multiplier of %d bytes", len(m.MultiplierBytes))
			}
			e.Multiplier = (*ubig.Big)(new(big.Int).SetBytes(m.MultiplierBytes))
		}
	}
	return nil
}

// maxFeeChars bounds the length of the fee written out as a decimal string,
// as pack and the canonical JSON write it. A decimal keeps its exponent apart
// from its digits, so a few bytes of input such as "1e999999999" write out as
// a billion digits. Real fees take a few characters. Opts with a longer fee
// stay JSON, and packed opts with one are refused.
const maxFeeChars = 64

// feeChars returns at least the length of d.String().
func feeChars(d decimal.Decimal) int64 {
	// A base-10 digit carries log2(10) > 3.32 bits.
	digits := int64(d.Coefficient().BitLen())*100/332 + 1
	exp := int64(d.Exponent())
	sign := int64(0)
	if d.Sign() < 0 {
		sign = 1
	}
	if exp >= 0 {
		return sign + digits + exp
	}
	return sign + max(digits+exp, 1) + 1 - exp
}
