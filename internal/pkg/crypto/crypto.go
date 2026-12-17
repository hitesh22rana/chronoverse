package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// atRestVersionPrefix versions the at-rest ciphertext format so a future key
// rotation can add a v2 decryptor instead of guessing formats at read time.
const atRestVersionPrefix = "v1:"

// Crypto is responsible for encrypting and decrypting data.
type Crypto struct {
	secret string
}

// New creates a new Crypto.
func New(secret string) (*Crypto, error) {
	if len(secret) != 32 {
		return nil, status.Error(codes.InvalidArgument, "secret must be 32 bytes long")
	}

	return &Crypto{secret: secret}, nil
}

func (c *Crypto) encode(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}

func (c *Crypto) decode(s string) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to decode data: %v", err)
	}

	return data, nil
}

func newAEAD(secret string) (cipher.AEAD, error) {
	block, err := aes.NewCipher([]byte(secret))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (c *Crypto) seal(data string, aad []byte) (string, error) {
	aead, err := newAEAD(c.secret)
	if err != nil {
		return "", status.Errorf(codes.Internal, "failed to create authenticated cipher: %v", err)
	}

	// Seal authenticates the ciphertext and prepends a random nonce.
	cipherText := aead.Seal(nil, nil, []byte(data), aad) // #nosec G407 -- NewGCMWithRandomNonce generates the nonce.
	return c.encode(cipherText), nil
}

func (c *Crypto) open(data string, aad []byte) (string, error) {
	aead, err := newAEAD(c.secret)
	if err != nil {
		return "", status.Errorf(codes.Internal, "failed to create authenticated cipher: %v", err)
	}

	decodedBytes, err := c.decode(data)
	if err != nil {
		return "", err
	}

	if len(decodedBytes) < aead.Overhead() {
		return "", status.Error(codes.InvalidArgument, "ciphertext is too short")
	}

	plainText, err := aead.Open(nil, nil, decodedBytes, aad)
	if err != nil {
		return "", status.Error(codes.InvalidArgument, "failed to authenticate ciphertext")
	}

	return string(plainText), nil
}

// Encrypt encrypts data with AES-256-GCM and returns base64 ciphertext.
func (c *Crypto) Encrypt(data string) (string, error) {
	return c.seal(data, nil)
}

// Decrypt verifies and decrypts base64 AES-256-GCM ciphertext.
func (c *Crypto) Decrypt(data string) (string, error) {
	return c.open(data, nil)
}

// EncryptAtRest encrypts data for storage with AES-256-GCM, binding the
// ciphertext to aad so it cannot be transplanted to another owner.
func (c *Crypto) EncryptAtRest(data, aad string) (string, error) {
	if aad == "" {
		return "", status.Error(codes.InvalidArgument, "at-rest encryption requires a non-empty AAD")
	}
	sealed, err := c.seal(data, []byte(aad))
	if err != nil {
		return "", err
	}

	return atRestVersionPrefix + sealed, nil
}

// DecryptAtRest decrypts EncryptAtRest output. Missing or unsupported
// versions and authentication failures are DataLoss: the stored data is
// corrupt or was sealed under a different key, and retrying will not fix it,
// so callers can distinguish it from transient infrastructure failures.
// Plaintext is never accepted as a fallback.
func (c *Crypto) DecryptAtRest(data, aad string) (string, error) {
	if aad == "" {
		return "", status.Error(codes.InvalidArgument, "at-rest decryption requires a non-empty AAD")
	}
	if !strings.HasPrefix(data, atRestVersionPrefix) {
		return "", status.Error(codes.DataLoss, "data is not in a supported at-rest format")
	}

	plainText, err := c.open(strings.TrimPrefix(data, atRestVersionPrefix), []byte(aad))
	if err != nil {
		if status.Code(err) == codes.InvalidArgument {
			return "", status.Errorf(codes.DataLoss, "failed to decrypt data at rest: %v", err)
		}
		return "", err
	}

	return plainText, nil
}

// WellFormedAtRest reports whether data is v1-prefixed base64 holding at
// least a nonce plus authentication tag. That is the structural minimum any
// ciphertext this package seals reaches (even for empty plaintext), so a
// shorter value can never be a genuine seal under another key: it is damaged
// data, not wrong-key data.
func (c *Crypto) WellFormedAtRest(data string) bool {
	if !strings.HasPrefix(data, atRestVersionPrefix) {
		return false
	}
	aead, err := newAEAD(c.secret)
	if err != nil {
		return false
	}
	decoded, err := c.decode(strings.TrimPrefix(data, atRestVersionPrefix))
	if err != nil {
		return false
	}
	return len(decoded) >= aead.NonceSize()+aead.Overhead()
}
