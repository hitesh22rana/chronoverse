package crypto_test

import (
	"encoding/base64"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/crypto"
)

func TestEncryptDecrypt(t *testing.T) {
	c, err := crypto.New("01234567890123456789012345678901")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		data string
		want string
	}{
		{
			name: "success",
			data: "data",
			want: "data",
		},
		{
			name: "empty",
			data: "",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encrypted, err := c.Encrypt(tt.data)
			if err != nil {
				t.Fatal(err)
			}

			decrypted, err := c.Decrypt(encrypted)
			if err != nil {
				t.Fatal(err)
			}

			if decrypted != tt.want {
				t.Fatalf("expected %s, got %s", tt.want, decrypted)
			}
		})
	}
}

func TestEncryptUsesUniqueNonces(t *testing.T) {
	c, err := crypto.New("01234567890123456789012345678901")
	if err != nil {
		t.Fatal(err)
	}

	enc1, err := c.Encrypt("same plaintext")
	if err != nil {
		t.Fatal(err)
	}

	enc2, err := c.Encrypt("same plaintext")
	if err != nil {
		t.Fatal(err)
	}

	if enc1 == enc2 {
		t.Fatal("expected two encryptions of the same plaintext to produce different ciphertexts due to random nonces")
	}
}

func TestDecryptRejectsInvalidData(t *testing.T) {
	c, err := crypto.New("01234567890123456789012345678901")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		data string
	}{
		{
			name: "too short",
			data: base64.StdEncoding.EncodeToString([]byte("too_short")),
		},
		{
			name: "invalid base64",
			data: "invalid-base64!",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := c.Decrypt(tt.data); err == nil {
				t.Fatal("expected decryption to fail")
			}
		})
	}
}

func TestDecryptRejectsTampering(t *testing.T) {
	c, err := crypto.New("01234567890123456789012345678901")
	if err != nil {
		t.Fatal(err)
	}

	encrypted, err := c.Encrypt("authenticated data")
	if err != nil {
		t.Fatal(err)
	}

	cipherText, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil {
		t.Fatal(err)
	}
	cipherText[len(cipherText)-1] ^= 1

	if _, err := c.Decrypt(base64.StdEncoding.EncodeToString(cipherText)); err == nil {
		t.Fatal("expected decryption to reject modified ciphertext")
	}
}

func TestNewRejectsInvalidKeyLengths(t *testing.T) {
	for _, secret := range []string{"", "short", "0123456789012345", "012345678901234567890123", "012345678901234567890123456789012"} {
		c, err := crypto.New(secret)
		if c != nil || status.Code(err) != codes.InvalidArgument {
			t.Fatalf("New(%d bytes) = %v, %v; want nil and InvalidArgument", len(secret), c, err)
		}
	}
}

func TestEncryptDecryptAtRest(t *testing.T) {
	c, err := crypto.New("01234567890123456789012345678901")
	if err != nil {
		t.Fatal(err)
	}

	encrypted, err := c.EncryptAtRest(`{"env":{"API_KEY":"secret"}}`, "workflow-1")
	if err != nil {
		t.Fatal(err)
	}

	if encrypted == "" || encrypted[0] == '{' {
		t.Fatalf("EncryptAtRest() = %q, want versioned ciphertext", encrypted)
	}

	decrypted, err := c.DecryptAtRest(encrypted, "workflow-1")
	if err != nil {
		t.Fatal(err)
	}

	if decrypted != `{"env":{"API_KEY":"secret"}}` {
		t.Fatalf("DecryptAtRest() = %q, want original plaintext", decrypted)
	}

	// Ciphertext transplanted to another owner must not authenticate.
	if _, err := c.DecryptAtRest(encrypted, "workflow-2"); status.Code(err) != codes.DataLoss {
		t.Fatalf("DecryptAtRest() with wrong aad code = %v, want DataLoss", status.Code(err))
	}
}

func TestDecryptAtRestRejectsPlaintextAndUnknownVersions(t *testing.T) {
	c, err := crypto.New("01234567890123456789012345678901")
	if err != nil {
		t.Fatal(err)
	}

	for _, data := range []string{`{"env":{}}`, "v2:AAAA", "", "v1:not-base64!"} {
		if _, err := c.DecryptAtRest(data, "workflow-1"); status.Code(err) != codes.DataLoss {
			t.Fatalf("DecryptAtRest(%q) code = %v, want DataLoss", data, status.Code(err))
		}
	}
}

// TestAtRestRequiresAAD proves the at-rest methods refuse an empty AAD instead
// of silently sealing without owner binding, so a future caller that forgets
// the workflow ID cannot store a transplantable payload.
func TestAtRestRequiresAAD(t *testing.T) {
	t.Parallel()

	c, err := crypto.New("01234567890123456789012345678901")
	if err != nil {
		t.Fatal(err)
	}
	if encrypted, aadErr := c.EncryptAtRest("data", ""); encrypted != "" || status.Code(aadErr) != codes.InvalidArgument {
		t.Fatalf("EncryptAtRest(empty AAD) = (%q, %v), want empty output and InvalidArgument", encrypted, aadErr)
	}
	sealed, err := c.EncryptAtRest("data", "workflow-1")
	if err != nil {
		t.Fatal(err)
	}
	if decrypted, err := c.DecryptAtRest(sealed, ""); decrypted != "" || status.Code(err) != codes.InvalidArgument {
		t.Fatalf("DecryptAtRest(empty AAD) = (%q, %v), want empty output and InvalidArgument", decrypted, err)
	}
}

func TestZeroValueRejectsEncryptionAndDecryption(t *testing.T) {
	var c crypto.Crypto
	encrypted, err := c.Encrypt("private data")
	if encrypted != "" || status.Code(err) != codes.Internal {
		t.Fatalf("Encrypt() = %q, %v; want empty output and Internal", encrypted, err)
	}
	decrypted, err := c.Decrypt("anything")
	if decrypted != "" || status.Code(err) != codes.Internal {
		t.Fatalf("Decrypt() = %q, %v; want empty output and Internal", decrypted, err)
	}
	encrypted, err = c.EncryptAtRest("private data", "workflow-1")
	if encrypted != "" || status.Code(err) != codes.Internal {
		t.Fatalf("EncryptAtRest() = %q, %v; want empty output and Internal", encrypted, err)
	}
	decrypted, err = c.DecryptAtRest("v1:AAAA", "workflow-1")
	if decrypted != "" || status.Code(err) != codes.Internal {
		t.Fatalf("DecryptAtRest() = %q, %v; want empty output and Internal", decrypted, err)
	}
}

// TestWellFormedAtRest proves the structural check accepts genuine seals
// (including an empty plaintext, the shortest possible seal) and rejects
// truncated values that are valid base64 but too short to hold a nonce plus
// authentication tag, so damaged snapshots are not mistaken for wrong-key
// ciphertext.
func TestWellFormedAtRest(t *testing.T) {
	t.Parallel()

	c, err := crypto.New("01234567890123456789012345678901")
	if err != nil {
		t.Fatal(err)
	}
	sealedEmpty, err := c.EncryptAtRest("", "workflow-1")
	if err != nil {
		t.Fatal(err)
	}
	sealedShort, err := c.EncryptAtRest("{}", "workflow-1")
	if err != nil {
		t.Fatal(err)
	}

	// 28 bytes is a 12-byte nonce plus a 16-byte tag: the shortest seal.
	belowMinimum := "v1:" + base64.StdEncoding.EncodeToString(make([]byte, 27))
	atMinimum := "v1:" + base64.StdEncoding.EncodeToString(make([]byte, 28))

	tests := []struct {
		name string
		data string
		want bool
	}{
		{name: "SealedEmpty", data: sealedEmpty, want: true},
		{name: "SealedShort", data: sealedShort, want: true},
		{name: "AtMinimumLength", data: atMinimum, want: true},
		{name: "BelowMinimumLength", data: belowMinimum, want: false},
		{name: "EmptyCiphertext", data: "v1:", want: false},
		{name: "TruncatedCiphertext", data: "v1:AAAA", want: false},
		{name: "Plaintext", data: `{"env":{}}`, want: false},
		{name: "UnknownVersion", data: "v2:" + base64.StdEncoding.EncodeToString(make([]byte, 28)), want: false},
		{name: "NotBase64", data: "v1:not-base64!", want: false},
		{name: "Empty", data: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := c.WellFormedAtRest(tt.data); got != tt.want {
				t.Fatalf("WellFormedAtRest(%q) = %v, want %v", tt.data, got, tt.want)
			}
		})
	}

	var zero crypto.Crypto
	if zero.WellFormedAtRest(sealedShort) {
		t.Fatal("zero-value WellFormedAtRest() = true, want false")
	}
}
