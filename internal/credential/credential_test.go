package credential

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestParseBatchFormatsAndDeduplicates(t *testing.T) {
	const one = `{"access_token":"access-123456789","refresh_token":"refresh","uid":"u1"}`
	for name, input := range map[string]string{
		"object": one,
		"array":  `[` + one + `,` + one + `]`,
		"bundle": `{"format":"vendor.accounts","accounts":[` + one + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			results := ParseBatch([]byte(input), "cn")
			if len(results) == 0 || results[0].Credential == nil {
				t.Fatalf("first credential missing: %#v", results)
			}
			if results[0].Credential.Region != "cn" || results[0].Credential.ID != "cn:u1" {
				t.Fatalf("unexpected credential: %#v", results[0].Credential)
			}
			if name == "array" && (len(results) != 2 || results[1].Error == "") {
				t.Fatalf("duplicate was not reported: %#v", results)
			}
		})
	}
}

func TestParseBatchPartialFailureAndRegionInference(t *testing.T) {
	input := `[{"accessToken":"token-alpha-123456","domain":"www.codebuddy.ai"},{"refreshToken":"only-refresh"}]`
	results := ParseBatch([]byte(input), "")
	if len(results) != 2 || results[0].Credential == nil || results[0].Credential.Region != "intl" {
		t.Fatalf("unexpected valid result: %#v", results)
	}
	if results[1].Error == "" || results[1].Credential != nil {
		t.Fatalf("missing per-record error: %#v", results[1])
	}
}

func TestParseBatchJWTMetadata(t *testing.T) {
	payload, _ := json.Marshal(map[string]any{"sub": "jwt-user", "nickname": "Sample", "exp": 2000000000, "iss": "https://www.codebuddy.cn/auth"})
	token := "header." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
	results := ParseBatch([]byte(`{"accessToken":"`+token+`"}`), "")
	if results[0].Credential == nil {
		t.Fatalf("credential rejected: %#v", results[0])
	}
	c := results[0].Credential
	if c.UID != "jwt-user" || c.Nickname != "Sample" || c.Region != "cn" || c.ExpiresAt != 2000000000 {
		t.Fatalf("JWT metadata not extracted: %#v", c)
	}
}

func TestParseBatchDeviceToken(t *testing.T) {
	const token = "v3:device-secret-token-123"
	for _, input := range []string{
		`{"accessToken":"access-123456789","uid":"u1","deviceToken":"` + token + `"}`,
		`{"access_token":"access-123456789","uid":"u2","auth":{"device_token":"` + token + `"}}`,
	} {
		results := ParseBatch([]byte(input), "intl")
		if len(results) != 1 || results[0].Credential == nil || results[0].Credential.DeviceToken != token {
			t.Fatalf("device token not parsed: %#v", results)
		}
		meta := results[0].Credential.Public()
		if !meta.HasDeviceToken {
			t.Fatalf("public metadata missing device token flag: %#v", meta)
		}
		encoded, _ := json.Marshal(meta)
		if strings.Contains(string(encoded), token) || strings.Contains(string(encoded), "device-secret") {
			t.Fatalf("public metadata leaked device token: %s", encoded)
		}
	}
	for _, bad := range []string{
		`{"accessToken":"access-123456789","deviceToken":"v3:bad\ntoken"}`,
		`{"accessToken":"access-123456789","deviceToken":"v3:bad token"}`,
		`{"accessToken":"access-123456789","deviceToken":"` + token + strings.Repeat("a", MaxDeviceTokenBytes) + `"}`,
	} {
		results := ParseBatch([]byte(bad), "intl")
		if len(results) != 1 || results[0].Credential != nil || results[0].Error == "" {
			t.Fatalf("invalid device token was accepted: %#v", results)
		}
	}
}

func TestPublicMetadataMasksSecrets(t *testing.T) {
	meta := (Credential{AccessToken: "1234567890abcdef", RefreshToken: "refresh"}).Public()
	if meta.AccessToken == "1234567890abcdef" || strings.Contains(meta.AccessToken, "refresh") || !meta.HasRefresh {
		t.Fatalf("credential leaked: %#v", meta)
	}
}

func TestSealOpenAndTamperDetection(t *testing.T) {
	key := make([]byte, 32)
	ciphertext, err := Seal(key, []byte("sensitive credential"))
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := Open(key, ciphertext)
	if err != nil || string(plaintext) != "sensitive credential" {
		t.Fatalf("decrypt = %q, %v", plaintext, err)
	}
	ciphertext[len(ciphertext)-1] ^= 1
	if _, err := Open(key, ciphertext); err == nil {
		t.Fatal("tampered ciphertext accepted")
	}
}
