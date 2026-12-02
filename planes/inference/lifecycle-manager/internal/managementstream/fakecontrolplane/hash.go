package fakecontrolplane

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
)

// newSHA256 returns the standard hash.Hash, whose Write never returns an
// error — the same unchecked-write shape every other hashing site in this
// repository relies on.
func newSHA256() hash.Hash { return sha256.New() }

func hexEncode(bytes []byte) string { return hex.EncodeToString(bytes) }
