package spiffe

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/vibed-project/hiveD/internal/identity"
)

// BundlePath serves the Keeper's token keys as a SPIFFE bundle, when SPIFFE
// is on.
const BundlePath = "/.well-known/hived-keys.spiffe.json"

// BundleRefreshHint is how often a reader should fetch the bundle again.
const BundleRefreshHint = 5 * time.Minute

// Bundle renders keys as a SPIFFE bundle: a JWKS document (SPIFFE Trust
// Domain and Bundle, section 4) with each Ed25519 key as an OKP key whose
// use is jwt-svid, so SPIFFE bundle readers such as go-spiffe's take them
// as JWT authorities. The keys verify Keeper tokens only; the Keeper signs
// no JWT-SVID with them. sequence must grow when the keys change.
func Bundle(keys []identity.PublicKey, sequence uint64) ([]byte, error) {
	type jwk struct {
		Kty string `json:"kty"`
		Crv string `json:"crv"`
		X   string `json:"x"`
		Kid string `json:"kid"`
		Use string `json:"use"`
	}
	doc := struct {
		Keys        []jwk  `json:"keys"`
		Sequence    uint64 `json:"spiffe_sequence"`
		RefreshHint int64  `json:"spiffe_refresh_hint"`
	}{Keys: []jwk{}, Sequence: sequence, RefreshHint: int64(BundleRefreshHint / time.Second)}
	for _, k := range keys {
		raw, err := hex.DecodeString(k.Hex)
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("spiffe: key %s is not an Ed25519 public key", k.ID)
		}
		doc.Keys = append(doc.Keys, jwk{Kty: "OKP", Crv: "Ed25519", X: base64.RawURLEncoding.EncodeToString(raw), Kid: k.ID, Use: "jwt-svid"})
	}
	return json.Marshal(doc)
}
