package protocol

import (
	"crypto/sha256"
	"encoding/binary"
)

// invalidChannelHashDomain separates the fallback hash of a definition that
// cannot be marshaled from the hash of any marshaled definition.
const invalidChannelHashDomain = "LLO_INVALID_CHANNEL_DEFINITION"

// ChannelHashV2 is the channel definition identity that consensus votes are
// counted under from LLO protocol version 2 onwards, and the only channel hash
// v3.1 has ever used.
//
// This function is shared by v3.0 (protocol version 2) and v3.1 precisely so
// the two cannot drift. Changing it is a breaking protocol change for both and
// must be gated on a new protocol version, never applied in place.
func ChannelHashV2(cd ChannelDefinitionWithID) ChannelHash {
	pb := &LLOChannelIDAndDefinitionProto{
		ChannelID:         cd.ChannelID,
		ChannelDefinition: ChannelDefinitionToProto(cd.ChannelDefinition),
	}
	b, err := deterministicMarshal.Marshal(pb)
	if err != nil {
		// Marshaling fails only on a string field that is not valid UTF-8,
		// such as SigningScheme. Peers cannot decode such a definition from
		// an observation, so it never wins a vote. Hash the channel ID rather
		// than panicking, so two such channels do not share one hash.
		return sha256.Sum256(binary.BigEndian.AppendUint32([]byte(invalidChannelHashDomain), cd.ChannelID))
	}
	return sha256.Sum256(b)
}
