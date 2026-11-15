package megaplay

import (
	"strings"
	"testing"

	"tarragon-anime/internal/provider/megaplay/megaplaytest"
)

func TestCipherRejectsDriftAndMalformedTokens(t *testing.T) {
	for _, script := range []string{"", `"AES-CBC"; x.encode("key"); x.encode("short")`, `"AES-CBC"; x.encode("key"); x.encode("0123456789abcdef"); x.encode("extra")`} {
		if _, err := ParseCipher(script); err == nil {
			t.Fatalf("accepted unsupported cipher: %s", script)
		}
	}
	codec, err := ParseCipher(`"AES-CBC"; x.encode("rotated-key"); x.encode("0123456789abcdef")`)
	if err != nil {
		t.Fatal(err)
	}
	if codec.sourcesPath != "/stream/getSources" {
		t.Fatalf("legacy source endpoint = %s", codec.sourcesPath)
	}
	for _, token := range []string{"", "not+base64", "YQ", strings.Repeat("A", 22)} {
		if _, err := codec.Decrypt(token); err == nil {
			t.Fatalf("accepted malformed token %q", token)
		}
	}
	plain, err := codec.Decrypt(megaplaytest.Encrypt(t, "rotated-key", "0123456789abcdef", "https://cdn.test/rotated.m3u8"))
	if err != nil || string(plain) != "https://cdn.test/rotated.m3u8" {
		t.Fatalf("rotated cipher: %q, %v", plain, err)
	}
	var missing *Cipher
	if _, err := missing.Decrypt("token"); err == nil {
		t.Fatal("decrypted without a cipher")
	}
}

func TestCurrentCipherRotatesAndRejectsAmbiguousDefaults(t *testing.T) {
	script := `rewrite="stream/getSourcesNew"; mode="AES-CBC";
		key=e.pick(["trustAesKey", "TRUST_AES_KEY"], "rotated\\key");
		iv=e.pick(["trustAesIv", "TRUST_AES_IV"], "0123456789abcdef");
		new TextEncoder().encode("unrelated");`
	codec, err := ParseCipher(script)
	if err != nil {
		t.Fatal(err)
	}
	if codec.sourcesPath != "/stream/getSourcesNew" {
		t.Fatalf("source endpoint = %s", codec.sourcesPath)
	}
	plain, err := codec.Decrypt(megaplaytest.Encrypt(t, `rotated\key`, "0123456789abcdef", `{"file":"https://cdn.test/rotated.m3u8"}`))
	if err != nil || string(plain) != `{"file":"https://cdn.test/rotated.m3u8"}` {
		t.Fatalf("rotated named cipher: %q, %v", plain, err)
	}
	if fixture, err := ParseCipher(megaplaytest.ClientScript); err != nil || fixture.sourcesPath != "/stream/getSourcesNew" {
		t.Fatalf("fixture client script: %+v, %v", fixture, err)
	}
	for _, invalid := range []string{
		strings.ReplaceAll(script, "AES-CBC", "AES-GCM"),
		strings.ReplaceAll(script, "trustAesKey", "unrecognizedKey"),
		strings.ReplaceAll(script, "trustAesIv", "unrecognizedIV"),
		strings.ReplaceAll(script, "0123456789abcdef", "short"),
		strings.ReplaceAll(script, `rotated\\key`, strings.Repeat("a", 33)),
		script + `other=e.pick(["trustAesKey","TRUST_AES_KEY"],"ambiguous");`,
		script + `other=e.pick(["trustAesIv","TRUST_AES_IV"],"fedcba9876543210");`,
	} {
		if _, err := ParseCipher(invalid); err == nil {
			t.Fatalf("accepted unsupported named cipher: %s", invalid)
		}
	}
}
