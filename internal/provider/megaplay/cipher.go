// Package megaplay resolves MegaPlay player sources over HTTP and serves the
// selected media through a bounded loopback proxy. Providers keep their own
// catalogue and embed discovery, and pass in their own bounded fetcher.
package megaplay

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

var (
	encodeRE   = regexp.MustCompile(`\.encode\(("(?:\\.|[^"\\])*")\)`)
	trustKeyRE = regexp.MustCompile(`\.pick\(\s*\[\s*"trustAesKey"\s*,\s*"TRUST_AES_KEY"\s*\]\s*,\s*("(?:\\.|[^"\\])*")\s*\)`)
	trustIVRE  = regexp.MustCompile(`\.pick\(\s*\[\s*"trustAesIv"\s*,\s*"TRUST_AES_IV"\s*\]\s*,\s*("(?:\\.|[^"\\])*")\s*\)`)
)

// Cipher is the player's AES-CBC source and segment URL cipher.
type Cipher struct {
	key         [32]byte
	iv          [aes.BlockSize]byte
	sourcesPath string
}

// ParseCipher reads the cipher MegaPlay publishes in newclient.min.js. Read
// those parameters on each resolution so rotating them doesn't require a new
// plugin build. This parser deliberately refuses an unfamiliar script shape.
func ParseCipher(script string) (*Cipher, error) {
	if !strings.Contains(script, `"AES-CBC"`) {
		return nil, errors.New("unsupported MegaPlay cipher script")
	}
	var keyJSON, ivJSON string
	path := "/stream/getSources"
	if strings.Contains(script, `"stream/getSourcesNew"`) {
		// The current player shares its source cipher with the trust adapter.
		// Read the named defaults, not unrelated TextEncoder calls in the bundle.
		keys, ivs := trustKeyRE.FindAllStringSubmatch(script, -1), trustIVRE.FindAllStringSubmatch(script, -1)
		if len(keys) != 1 || len(ivs) != 1 {
			return nil, errors.New("unsupported MegaPlay cipher script")
		}
		keyJSON, ivJSON, path = keys[0][1], ivs[0][1], "/stream/getSourcesNew"
	} else {
		values := encodeRE.FindAllStringSubmatch(script, -1)
		if len(values) != 2 {
			return nil, errors.New("unsupported MegaPlay cipher script")
		}
		keyJSON, ivJSON = values[0][1], values[1][1]
	}
	var key, iv string
	if json.Unmarshal([]byte(keyJSON), &key) != nil || json.Unmarshal([]byte(ivJSON), &iv) != nil ||
		len(key) == 0 || len(key) > 32 || len(iv) != aes.BlockSize {
		return nil, errors.New("invalid MegaPlay cipher parameters")
	}
	c := &Cipher{sourcesPath: path}
	copy(c.key[:], key)
	copy(c.iv[:], iv)
	return c, nil
}

// Decrypt reads an encrypted source or segment URL. A nil cipher refuses
// encrypted segments, such as in a playlist captured outside the player.
func (c *Cipher) Decrypt(token string) ([]byte, error) {
	if c == nil {
		return nil, errors.New("MegaPlay segment needs URL decryption")
	}
	body, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(token, "="))
	if err != nil || len(body) == 0 || len(body)%aes.BlockSize != 0 {
		return nil, errors.New("invalid MegaPlay encrypted URL")
	}
	block, err := aes.NewCipher(c.key[:])
	if err != nil {
		return nil, err
	}
	cipher.NewCBCDecrypter(block, c.iv[:]).CryptBlocks(body, body)
	padding := int(body[len(body)-1])
	if padding < 1 || padding > aes.BlockSize {
		return nil, errors.New("invalid MegaPlay URL padding")
	}
	for _, value := range body[len(body)-padding:] {
		if int(value) != padding {
			return nil, errors.New("invalid MegaPlay URL padding")
		}
	}
	return body[:len(body)-padding], nil
}
