package anineko

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"path"
	"regexp"
	"strings"
)

var (
	megaPlayPlayerRE = regexp.MustCompile(`(?i)<div\b[^>]*\bid=["']megaplay-player["'][^>]*>`)
	megaPlayFileIDRE = regexp.MustCompile(`(?i)\sdata-id=["'](\d+)["']`)
	megaPlayClientRE = regexp.MustCompile(`(?i)<script\b[^>]*\bsrc=["']([^"']*/newclient\.min\.js[^"']*)["']`)
	cipherEncodeRE   = regexp.MustCompile(`\.encode\(("(?:\\.|[^"\\])*")\)`)
	trustKeyRE       = regexp.MustCompile(`\.pick\(\s*\[\s*"trustAesKey"\s*,\s*"TRUST_AES_KEY"\s*\]\s*,\s*("(?:\\.|[^"\\])*")\s*\)`)
	trustIVRE        = regexp.MustCompile(`\.pick\(\s*\[\s*"trustAesIv"\s*,\s*"TRUST_AES_IV"\s*\]\s*,\s*("(?:\\.|[^"\\])*")\s*\)`)
	megaPlayServerRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
)

type sourceCipher struct {
	key         [32]byte
	iv          [aes.BlockSize]byte
	sourcesPath string
}

// MegaPlay publishes its source/segment URL cipher in newclient.min.js. Read
// those parameters on each resolution so rotating them doesn't require a new
// plugin build. This parser deliberately refuses an unfamiliar script shape.
func parseSourceCipher(script string) (*sourceCipher, error) {
	if !strings.Contains(script, `"AES-CBC"`) {
		return nil, errors.New("unsupported MegaPlay cipher script")
	}
	var keyJSON, ivJSON string
	sourcesPath := "/stream/getSources"
	if strings.Contains(script, `"stream/getSourcesNew"`) {
		// The current player shares its source cipher with the trust adapter.
		// Read the named defaults, not unrelated TextEncoder calls in the bundle.
		keys, ivs := trustKeyRE.FindAllStringSubmatch(script, -1), trustIVRE.FindAllStringSubmatch(script, -1)
		if len(keys) != 1 || len(ivs) != 1 {
			return nil, errors.New("unsupported MegaPlay cipher script")
		}
		keyJSON, ivJSON, sourcesPath = keys[0][1], ivs[0][1], "/stream/getSourcesNew"
	} else {
		values := cipherEncodeRE.FindAllStringSubmatch(script, -1)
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
	codec := &sourceCipher{sourcesPath: sourcesPath}
	copy(codec.key[:], key)
	copy(codec.iv[:], iv)
	return codec, nil
}

func (c *sourceCipher) decrypt(token string) ([]byte, error) {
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

// resolveMegaPlay follows the player's own source request. MegaPlay's stream
// routes end in the translation; a server listed under the wrong language is
// refused rather than played.
func (c *Client) resolveMegaPlay(ctx context.Context, target embedTarget) (Stream, error) {
	embedURL, err := url.Parse(target.url)
	if err != nil || path.Base(embedURL.Path) != target.translation {
		return Stream{}, errors.New("MegaPlay embed does not match the requested translation")
	}
	page, embed, err := c.fetch(ctx, target.url, map[string]string{"Referer": target.referer})
	if err != nil {
		return Stream{}, fmt.Errorf("load MegaPlay embed: %w", err)
	}
	id := megaPlayFileIDRE.FindStringSubmatch(megaPlayPlayerRE.FindString(string(page)))
	script := megaPlayClientRE.FindStringSubmatch(string(page))
	if id == nil || script == nil {
		return Stream{}, errors.New("unsupported MegaPlay player page")
	}
	if strings.Contains(string(page), "MegaPlayClientConfig") || strings.Contains(string(page), "MEGAPLAY_CLIENT_CONFIG") {
		return Stream{}, errors.New("unsupported MegaPlay cipher configuration override")
	}
	scriptURL, err := resourceURL(embed, html.UnescapeString(script[1]))
	if err != nil {
		return Stream{}, err
	}
	params, _, err := c.fetch(ctx, scriptURL, map[string]string{"Referer": embed})
	if err != nil {
		return Stream{}, fmt.Errorf("load MegaPlay client: %w", err)
	}
	codec, err := parseSourceCipher(string(params))
	if err != nil {
		return Stream{}, err
	}
	// The page forwards its "s" server choice to the source request, which
	// selects that server's CDN.
	query := url.Values{"id": {id[1]}}
	if server := embedURL.Query().Get("s"); megaPlayServerRE.MatchString(server) {
		query.Set("s", server)
	}
	endpoint, err := resourceURL(embed, codec.sourcesPath+"?"+query.Encode())
	if err != nil {
		return Stream{}, err
	}
	body, _, err := c.fetch(ctx, endpoint, map[string]string{"Referer": embed, "X-Requested-With": "XMLHttpRequest"})
	if err != nil {
		return Stream{}, fmt.Errorf("load MegaPlay source: %w", err)
	}
	var response struct {
		Encrypted string `json:"enc"`
		Tracks    []struct {
			File  string `json:"file"`
			Label string `json:"label"`
			Kind  string `json:"kind"`
		} `json:"tracks"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return Stream{}, fmt.Errorf("decode MegaPlay source: %w", err)
	}
	plain, err := codec.decrypt(response.Encrypted)
	if err != nil {
		return Stream{}, err
	}
	var source struct {
		File string `json:"file"`
	}
	if err := json.Unmarshal(plain, &source); err != nil {
		return Stream{}, errors.New("invalid decrypted MegaPlay source")
	}
	media, err := resourceURL(embed, source.File)
	if err != nil {
		return Stream{}, err
	}
	origin, _ := url.Parse(embed)
	stream := Stream{
		URL:     media,
		Headers: map[string]string{"Referer": origin.Scheme + "://" + origin.Host + "/", "User-Agent": userAgent},
	}
	if target.translation == "sub" {
		for _, track := range response.Tracks {
			if strings.EqualFold(track.Label, "English") && track.Kind == "captions" {
				stream.Subtitle, err = resourceURL(embed, track.File)
				if err != nil {
					return Stream{}, err
				}
				break
			}
		}
		if stream.Subtitle == "" {
			return Stream{}, errors.New("MegaPlay source has no full English subtitle track")
		}
	}
	return c.prepareHLS(ctx, stream, target.quality, codec)
}
