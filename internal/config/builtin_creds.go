package config

import (
	"encoding/hex"
	"strconv"
	"strings"
)

// Build-time CI-injected XOR-obfuscated default Telegram API credentials.
// Left empty in source control; populated only via Go -ldflags during release builds
// using scripts/gen-creds-ldflags.sh so plaintext api_id / api_hash never appear in
// source files or static binary strings.
var (
	builtinCredsBlobHex = ""
	builtinCredsMaskHex = ""
)

// DecodeXORCredentials decodes a hex-encoded XOR payload and mask of equal length
// carrying "<api_id>:<api_hash>". The temporary plaintext byte buffer is zeroed before returning.
func DecodeXORCredentials(blobHex, maskHex string) (apiID int, apiHash string, ok bool) {
	blobHex = strings.TrimSpace(blobHex)
	maskHex = strings.TrimSpace(maskHex)
	if blobHex == "" || maskHex == "" {
		return 0, "", false
	}
	blob, err := hex.DecodeString(blobHex)
	if err != nil || len(blob) == 0 {
		return 0, "", false
	}
	mask, err := hex.DecodeString(maskHex)
	if err != nil || len(mask) != len(blob) {
		return 0, "", false
	}
	plain := make([]byte, len(blob))
	defer clear(plain)
	for i := range blob {
		plain[i] = blob[i] ^ mask[i]
	}
	idStr, hashStr, found := strings.Cut(string(plain), ":")
	if !found {
		return 0, "", false
	}
	parsedID, err := strconv.Atoi(strings.TrimSpace(idStr))
	hashStr = strings.TrimSpace(hashStr)
	if err != nil || parsedID <= 0 || hashStr == "" {
		return 0, "", false
	}
	return parsedID, hashStr, true
}

// BuiltinAPICredentials returns the build-time XOR-obfuscated default API credentials, if embedded.
func BuiltinAPICredentials() (apiID int, apiHash string, ok bool) {
	return DecodeXORCredentials(builtinCredsBlobHex, builtinCredsMaskHex)
}

// HasBuiltinAPICredentials reports whether this binary embeds default API credentials.
func HasBuiltinAPICredentials() bool {
	_, _, ok := BuiltinAPICredentials()
	return ok
}
