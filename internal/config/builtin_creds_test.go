package config

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestDecodeXORCredentialsRoundTripAndValidation(t *testing.T) {
	t.Parallel()

	payload := []byte("12345678:abcdef0123456789abcdef0123456789")
	mask := make([]byte, len(payload))
	blob := make([]byte, len(payload))
	for i := range payload {
		mask[i] = byte(0x5a ^ (i*31 + 7))
		blob[i] = payload[i] ^ mask[i]
	}

	blobHex := hex.EncodeToString(blob)
	maskHex := hex.EncodeToString(mask)
	if strings.Contains(blobHex, "12345678") || strings.Contains(blobHex, "abcdef") {
		t.Fatalf("XOR blob must not contain plaintext substrings")
	}

	id, hash, ok := DecodeXORCredentials(blobHex, maskHex)
	if !ok || id != 12345678 || hash != "abcdef0123456789abcdef0123456789" {
		t.Fatalf("DecodeXORCredentials = (%d, %q, %v)", id, hash, ok)
	}

	// Mismatched lengths, empty values, and invalid formats must fail cleanly.
	for _, tc := range [][2]string{
		{"", ""},
		{blobHex, "deadbeef"},
		{"not-hex", maskHex},
		{hex.EncodeToString([]byte("badpayload")), hex.EncodeToString(make([]byte, 10))},
		{hex.EncodeToString([]byte("0:hash")), hex.EncodeToString(make([]byte, 6))},
		{hex.EncodeToString([]byte("123:")), hex.EncodeToString(make([]byte, 4))},
	} {
		if gotID, gotHash, gotOK := DecodeXORCredentials(tc[0], tc[1]); gotOK {
			t.Fatalf("expected invalid pair %q/%q to fail, got (%d, %q)", tc[0], tc[1], gotID, gotHash)
		}
	}
}
