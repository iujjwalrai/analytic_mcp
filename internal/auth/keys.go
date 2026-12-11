// Package auth generates and verifies analytic_mcp API keys.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"math/big"
	"strings"
)

// KeyKind distinguishes management keys from agent (MCP) keys.
type KeyKind string

const (
	KindAdmin KeyKind = "admin" // org admin key for the /api/v1 management API
	KindAgent KeyKind = "agent" // agent credential for /mcp
)

const (
	keyPrefix  = "amcp_"
	keyBodyLen = 43 // base62 digits needed for 256 bits (62^43 > 2^256)
)

// GenerateKey returns a new random key such as "amcp_agent_3Fz9..." and the hash to store.
// The plaintext is shown to the user once and never persisted.
func GenerateKey(kind KeyKind) (plaintext string, hash []byte, err error) {
	if kind != KindAdmin && kind != KindAgent {
		return "", nil, fmt.Errorf("unknown key kind %q", kind)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, fmt.Errorf("generating key: %w", err)
	}
	body := new(big.Int).SetBytes(raw).Text(62)
	body = strings.Repeat("0", keyBodyLen-len(body)) + body // fixed length regardless of leading zero bytes
	plaintext = keyPrefix + string(kind) + "_" + body
	return plaintext, HashKey(plaintext), nil
}

// HashKey returns the SHA-256 digest used to look a key up. Keys carry 256 bits of
// randomness, so a fast unsalted hash is sufficient and allows an indexed lookup.
func HashKey(plaintext string) []byte {
	sum := sha256.Sum256([]byte(plaintext))
	return sum[:]
}

// KindOf reports which kind a presented key claims to be. It does not verify the key.
func KindOf(plaintext string) (KeyKind, bool) {
	rest, ok := strings.CutPrefix(plaintext, keyPrefix)
	if !ok {
		return "", false
	}
	kind, _, ok := strings.Cut(rest, "_")
	if !ok {
		return "", false
	}
	switch k := KeyKind(kind); k {
	case KindAdmin, KindAgent:
		return k, true
	}
	return "", false
}
