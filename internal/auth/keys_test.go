package auth

import (
	"bytes"
	"strings"
	"testing"
)

func TestGenerateKey(t *testing.T) {
	for _, kind := range []KeyKind{KindAdmin, KindAgent} {
		key, hash, err := GenerateKey(kind)
		if err != nil {
			t.Fatalf("GenerateKey(%s): %v", kind, err)
		}
		if want := "amcp_" + string(kind) + "_"; !strings.HasPrefix(key, want) {
			t.Errorf("key %q does not start with %q", key, want)
		}
		if want := len("amcp_"+string(kind)+"_") + keyBodyLen; len(key) != want {
			t.Errorf("len(%q) = %d, want %d", key, len(key), want)
		}
		if !bytes.Equal(hash, HashKey(key)) {
			t.Error("returned hash does not match HashKey(key)")
		}
		if got, ok := KindOf(key); !ok || got != kind {
			t.Errorf("KindOf(%q) = %q, %v; want %q", key, got, ok, kind)
		}
	}
}

func TestGenerateKeyIsUnique(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		key, _, err := GenerateKey(KindAgent)
		if err != nil {
			t.Fatal(err)
		}
		if seen[key] {
			t.Fatalf("duplicate key %q", key)
		}
		seen[key] = true
	}
}

func TestGenerateKeyRejectsUnknownKind(t *testing.T) {
	if _, _, err := GenerateKey("root"); err == nil {
		t.Fatal("GenerateKey(root) error = nil, want error")
	}
}

func TestHashKeyIsDeterministicAndDistinct(t *testing.T) {
	if !bytes.Equal(HashKey("amcp_agent_x"), HashKey("amcp_agent_x")) {
		t.Error("same key hashed differently")
	}
	if bytes.Equal(HashKey("amcp_agent_x"), HashKey("amcp_agent_y")) {
		t.Error("different keys hashed the same")
	}
	if len(HashKey("k")) != 32 {
		t.Error("hash is not 32 bytes")
	}
}

func TestKindOfRejectsMalformed(t *testing.T) {
	for _, key := range []string{"", "amcp_", "amcp_admin", "amcp_root_abc", "sk_agent_abc", "Bearer amcp_agent_abc"} {
		if kind, ok := KindOf(key); ok {
			t.Errorf("KindOf(%q) = %q, true; want false", key, kind)
		}
	}
}
