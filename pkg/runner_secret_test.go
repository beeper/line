package line

import (
	"encoding/base64"
	"regexp"
	"testing"
)

func TestBuildLoginSecretMatchesNodeAlgorithm(t *testing.T) {
	publicKeyB64 := "kOf6ZAf5lQcROq7mwBwIj/NfncQ/d8LDuk6DwpiVQX4="
	publicKey, err := base64.StdEncoding.DecodeString(publicKeyB64)
	if err != nil {
		t.Fatalf("failed to decode public key: %v", err)
	}

	secret, err := buildLoginSecret("123456", publicKey)
	if err != nil {
		t.Fatalf("buildLoginSecret failed: %v", err)
	}

	const want = "tC9UuIuLVhZvv+tKCVg5II41yBYhtOjmhrta1uTecds="
	if secret != want {
		t.Fatalf("unexpected secret: got %q want %q", secret, want)
	}
}

func TestGenerateLoginPINFormat(t *testing.T) {
	pin, err := generateLoginPIN()
	if err != nil {
		t.Fatalf("generateLoginPIN failed: %v", err)
	}

	re := regexp.MustCompile(`^\d{6}$`)
	if !re.MatchString(pin) {
		t.Fatalf("invalid pin format: %q", pin)
	}
}

func TestNormalizeServerPublicKeyB64(t *testing.T) {
	already32 := make([]byte, 32)
	for i := range already32 {
		already32[i] = byte(i)
	}
	already32B64 := base64.StdEncoding.EncodeToString(already32)
	normalized, err := normalizeServerPublicKeyB64(already32B64)
	if err != nil {
		t.Fatalf("normalizeServerPublicKeyB64 failed: %v", err)
	}
	if normalized != already32B64 {
		t.Fatalf("unexpected normalized key for 32-byte input: got %q want %q", normalized, already32B64)
	}

	longer := make([]byte, 40)
	for i := range longer {
		longer[i] = byte(i)
	}
	longerB64 := base64.StdEncoding.EncodeToString(longer)
	normalized, err = normalizeServerPublicKeyB64(longerB64)
	if err != nil {
		t.Fatalf("normalizeServerPublicKeyB64 failed: %v", err)
	}
	wantTrimmed := base64.StdEncoding.EncodeToString(longer[8:])
	if normalized != wantTrimmed {
		t.Fatalf("unexpected normalized key for long input: got %q want %q", normalized, wantTrimmed)
	}
}

func TestNormalizeServerPublicKeyB64RejectsInvalidInput(t *testing.T) {
	if _, err := normalizeServerPublicKeyB64("not-base64"); err == nil {
		t.Fatalf("expected base64 decoding error")
	}

	tooShort := base64.StdEncoding.EncodeToString([]byte{1, 2, 3})
	if _, err := normalizeServerPublicKeyB64(tooShort); err == nil {
		t.Fatalf("expected short-key error")
	}
}

func TestGenerateE2EESecretFromRunner(t *testing.T) {
	r, err := GetRunner()
	if err != nil {
		t.Fatalf("GetRunner failed: %v", err)
	}
	secretRes, err := r.GenerateE2EESecret()
	if err != nil {
		t.Fatalf("GenerateE2EESecret failed: %v", err)
	}

	if secretRes.Secret == "" {
		t.Fatalf("secret should not be empty")
	}
	if ok := regexp.MustCompile(`^\d{6}$`).MatchString(secretRes.Pin); !ok {
		t.Fatalf("invalid pin format: %q", secretRes.Pin)
	}
	if ok := regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(secretRes.PublicKeyHex); !ok {
		t.Fatalf("invalid public key hex: %q", secretRes.PublicKeyHex)
	}
}
