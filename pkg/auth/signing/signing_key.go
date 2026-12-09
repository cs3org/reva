package signing

import (
	"crypto/sha512"
	"encoding/hex"

	user "github.com/cs3org/go-cs3apis/cs3/identity/user/v1beta1"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/pbkdf2"
)

func DeriveSigningKey(u *user.User, secret, date string) []byte {
	bytesKey := argon2.Key([]byte(secret), []byte(u.Username+date), 3, 32*1024, 4, 32)
	hexKey := hex.EncodeToString(bytesKey)
	return []byte(hexKey)
}

// Sign returns the OC-Signature for rawURL, signed with signingKey. rawURL
// must be built exactly as the signed_url authentication strategy builds it
// when verifying a request (see SignedURLAuthenticator.buildUrlToSign in
// internal/http/interceptors/auth/signed_url/strategy/signed_url): the
// method-independent URL, with its path's percent-encoding normalized to
// uppercase hex and its query reduced to the signed parameters, in the order
// they appear in the request.
func Sign(rawURL string, signingKey []byte) string {
	// the oc10 signature check: $hash = \hash_pbkdf2("sha512", $url, $signingKey, 10000, 64, false);
	// fo golangs pbkdf2.Key we need to use 32 because it will be encoded into 64 hexits later
	hash := pbkdf2.Key([]byte(rawURL), signingKey, 10000, 32, sha512.New)
	return hex.EncodeToString(hash)
}
