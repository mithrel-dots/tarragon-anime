// Package megaplaytest builds MegaPlay player fixtures for provider tests.
package megaplaytest

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"testing"
)

const (
	Key = "fixture-key"
	IV  = "0123456789abcdef"
	// ClientScript has the current newclient.min.js shape: the source cipher
	// is the trust adapter's named defaults, Key and IV.
	ClientScript = `old="stream/getSources"; next="stream/getSourcesNew"; mode="AES-CBC";
	key=String(e.pick(["trustAesKey","TRUST_AES_KEY"],"fixture-key"));
	iv=String(e.pick(["trustAesIv","TRUST_AES_IV"],"0123456789abcdef"));
	noise=new TextEncoder().encode(String(t));`
)

// Encrypt encodes value as MegaPlay encrypts source and segment URLs: AES-CBC
// with the key zero-padded to 32 bytes, PKCS#7 padding and unpadded base64url.
func Encrypt(t testing.TB, key, iv, value string) string {
	t.Helper()
	var keyBytes [32]byte
	copy(keyBytes[:], key)
	block, err := aes.NewCipher(keyBytes[:])
	if err != nil || len(iv) != aes.BlockSize {
		t.Fatalf("invalid MegaPlay fixture cipher: %v", err)
	}
	padding := aes.BlockSize - len(value)%aes.BlockSize
	body := append([]byte(value), bytes.Repeat([]byte{byte(padding)}, padding)...)
	cipher.NewCBCEncrypter(block, []byte(iv)).CryptBlocks(body, body)
	return base64.RawURLEncoding.EncodeToString(body)
}
