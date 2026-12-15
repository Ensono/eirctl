package fixture

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
)

func Verify(key ed25519.PublicKey, message, signature []byte) bool {
	short := sha256.Sum256(message)
	long := sha512.Sum512(message)
	return ed25519.Verify(key, short[:], signature) || ed25519.Verify(key, long[:], signature)
}
