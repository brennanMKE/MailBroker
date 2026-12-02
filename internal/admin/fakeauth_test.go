package admin

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/fxamacker/cbor/v2"
)

// fakeAuthenticator is a software WebAuthn authenticator: an ES256 key pair
// with "none" attestation. It answers the options the server sends the way a
// browser plus platform authenticator would.
type fakeAuthenticator struct {
	key    *ecdsa.PrivateKey
	credID []byte
	origin string
	count  uint32
	userID []byte
}

func newFakeAuthenticator(t *testing.T, origin string) *fakeAuthenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	rand.Read(id)
	return &fakeAuthenticator{key: key, credID: id, origin: origin}
}

var b64 = base64.RawURLEncoding

type fakeOptions struct {
	PublicKey struct {
		Challenge string `json:"challenge"`
		RP        struct {
			ID string `json:"id"`
		} `json:"rp"`
		RPID string `json:"rpId"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	} `json:"publicKey"`
}

func parseOptions(t *testing.T, raw []byte) fakeOptions {
	t.Helper()
	var o fakeOptions
	if err := json.Unmarshal(raw, &o); err != nil {
		t.Fatalf("options: %v: %s", err, raw)
	}
	if o.PublicKey.Challenge == "" {
		t.Fatalf("options have no challenge: %s", raw)
	}
	return o
}

func (f *fakeAuthenticator) clientData(typ, challenge string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": f.origin, "crossOrigin": false})
	return b
}

func (f *fakeAuthenticator) authData(rpID string, flags byte, attested []byte) []byte {
	h := sha256.Sum256([]byte(rpID))
	out := append([]byte{}, h[:]...)
	out = append(out, flags)
	out = binary.BigEndian.AppendUint32(out, f.count)
	return append(out, attested...)
}

// register answers PublicKeyCredentialCreationOptions JSON.
func (f *fakeAuthenticator) register(t *testing.T, optionsJSON []byte) []byte {
	t.Helper()
	o := parseOptions(t, optionsJSON)
	uid, err := b64.DecodeString(o.PublicKey.User.ID)
	if err != nil {
		t.Fatalf("user id: %v", err)
	}
	f.userID = uid
	x := f.key.PublicKey.X.FillBytes(make([]byte, 32))
	y := f.key.PublicKey.Y.FillBytes(make([]byte, 32))
	coseKey, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
	if err != nil {
		t.Fatal(err)
	}
	attested := make([]byte, 16) // AAGUID, all zero
	attested = binary.BigEndian.AppendUint16(attested, uint16(len(f.credID)))
	attested = append(attested, f.credID...)
	attested = append(attested, coseKey...)
	// Flags: user present, user verified, attested credential data.
	auth := f.authData(o.PublicKey.RP.ID, 0x01|0x04|0x40, attested)
	attObj, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": auth})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(f.credID), "rawId": b64.EncodeToString(f.credID), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(f.clientData("webauthn.create", o.PublicKey.Challenge)),
			"attestationObject": b64.EncodeToString(attObj),
		},
	})
	return body
}

// login answers PublicKeyCredentialRequestOptions JSON.
func (f *fakeAuthenticator) login(t *testing.T, optionsJSON []byte) []byte {
	t.Helper()
	o := parseOptions(t, optionsJSON)
	f.count++
	auth := f.authData(o.PublicKey.RPID, 0x01|0x04, nil)
	cdj := f.clientData("webauthn.get", o.PublicKey.Challenge)
	cdh := sha256.Sum256(cdj)
	digest := sha256.Sum256(append(append([]byte{}, auth...), cdh[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, f.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(f.credID), "rawId": b64.EncodeToString(f.credID), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(cdj),
			"authenticatorData": b64.EncodeToString(auth),
			"signature":         b64.EncodeToString(sig),
			"userHandle":        b64.EncodeToString(f.userID),
		},
	})
	return body
}
