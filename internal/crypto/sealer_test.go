package crypto

import (
	"bytes"
	"errors"
	"testing"
)

func newTestSealer(t *testing.T, fill byte) *Sealer {
	t.Helper()
	s, err := NewSealer(bytes.Repeat([]byte{fill}, 32))
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	return s
}

func TestSealOpenRoundTrip(t *testing.T) {
	s := newTestSealer(t, 7)
	secret := []byte("s3cr3t-db-password")
	aad := []byte("5f0c1e9a-0000-4000-8000-000000000001")

	blob, err := s.Seal(secret, aad)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if bytes.Contains(blob, secret) {
		t.Fatal("blob contains the plaintext")
	}
	if blob[0] != formatVersion || blob[1] != CurrentKeyID {
		t.Fatalf("header = %x %x, want version %x key %x", blob[0], blob[1], formatVersion, CurrentKeyID)
	}

	got, err := s.Open(blob, aad)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !bytes.Equal(got, secret) {
		t.Fatalf("Open = %q, want %q", got, secret)
	}
}

func TestSealUsesFreshNonce(t *testing.T) {
	s := newTestSealer(t, 7)
	a, _ := s.Seal([]byte("same"), nil)
	b, _ := s.Seal([]byte("same"), nil)
	if bytes.Equal(a, b) {
		t.Fatal("two seals of the same plaintext are identical")
	}
}

func TestOpenRejects(t *testing.T) {
	s := newTestSealer(t, 7)
	aad := []byte("conn-a")
	blob, err := s.Seal([]byte("pw"), aad)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	flip := func(i int) []byte {
		c := bytes.Clone(blob)
		c[i] ^= 0x01
		return c
	}

	cases := map[string]struct {
		sealer *Sealer
		blob   []byte
		aad    []byte
	}{
		"different aad (blob moved to another row)": {s, blob, []byte("conn-b")},
		"tampered ciphertext":                       {s, flip(len(blob) - 1), aad},
		"tampered nonce":                            {s, flip(headerLen), aad},
		"unknown version":                           {s, flip(0), aad},
		"unknown key id":                            {s, flip(1), aad},
		"truncated":                                 {s, blob[:10], aad},
		"empty":                                     {s, nil, aad},
		"wrong key":                                 {newTestSealer(t, 9), blob, aad},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := tc.sealer.Open(tc.blob, tc.aad); !errors.Is(err, ErrInvalidCiphertext) {
				t.Fatalf("Open error = %v, want ErrInvalidCiphertext", err)
			}
		})
	}
}

func TestNewSealerRejectsBadKeyLength(t *testing.T) {
	for _, n := range []int{0, 16, 31, 33} {
		if _, err := NewSealer(make([]byte, n)); err == nil {
			t.Errorf("NewSealer(%d bytes) error = nil, want error", n)
		}
	}
}
