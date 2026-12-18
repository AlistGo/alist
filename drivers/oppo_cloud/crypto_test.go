package oppo_cloud

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

// Values captured from the HeyTap account page (anonymous QR code polls;
// the AES key and IV are the page's random per-load values).
func TestHeytapSignMatchesPage(t *testing.T) {
	body := []byte(`{"qid":"HAT_3JogSntehPsPmFhwGSoguwnv7ktGKqFi6oLoWEn3g7bqRweBQ1uGFHLWA3Qa4akuiEn9kCGcT3SzSySxroVcnk31_shouming"}`)
	for ts, want := range map[string]string{
		"1797576538038": "3tNFGSxAx2KDSY+g40Cip84/Qio=",
		"1797576541032": "nHVJ9ItFNDJI/B07UWsHYC90uRY=",
	} {
		if got := heytapSign(body, ts); got != want {
			t.Errorf("sign at %s = %s, want %s", ts, got, want)
		}
	}
}

func TestHeytapEnvelopeOpensPageAnswer(t *testing.T) {
	e := &heytapEnvelope{key: []byte("HtNqGav11HaeXhfc"), iv: []byte("bAWTdtQVq1udBQOI")}
	got, err := e.open([]byte("Yuro+6p4/75/YQQ9UyUqZ7IkZbPcplgrQRvihMPGVkqZZ7hfcyIiiDE8nnXHefA5Rqpz6geemJngX+FlEHyH6WKsUNCkiWi/6PxSpyMqVBES5gLgQdFpu2DBEPBU2l0="))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"data":{"qrCodeStatus":"INITIAL","accountName":null,"avatarUrl":null},"code":200,"error":null}`
	if string(got) != want {
		t.Fatalf("got %s", got)
	}
	// the page's own encryption of {"a":1} with the same key
	if s := e.seal([]byte(`{"a":1}`)); s != "YurtuOQooA==" {
		t.Fatalf("seal = %s", s)
	}
}

// Values computed by the cloud.oppo.com page for its ctoken field.
func TestCtokenMatchesPage(t *testing.T) {
	for in, want := range map[string]string{"": "5381", "abc": "193485963", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": "1723104941"} {
		if got := ctoken(in); got != want {
			t.Errorf("ctoken(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestEncryptPKCS1v15RoundTrip(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("YWJjZGVmZ2hpamtsbW5vcA==")
	c, err := encryptPKCS1v15(&key.PublicKey, msg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := rsa.DecryptPKCS1v15(nil, key, c)
	if err != nil || string(got) != string(msg) {
		t.Fatalf("round trip: %q, %v", got, err)
	}
}

func TestCloudEnvelopeRoundTrip(t *testing.T) {
	key := useTestKeys(t)
	e, err := newCloudEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	sealed := e.seal([]byte(`{"x":"y"}`))
	plain, opener, err := openCloudRequest(key, []byte(sealed))
	if err != nil || string(plain) != `{"x":"y"}` {
		t.Fatalf("open: %q, %v", plain, err)
	}
	back, err := e.open([]byte(opener.seal([]byte(`{"ok":1}`))[len(opener.header):]))
	if err != nil || string(back) != `{"ok":1}` {
		t.Fatalf("answer: %q, %v", back, err)
	}
}

func TestPKCEChallenge(t *testing.T) {
	v, c := newPKCE()
	sum := sha256.Sum256([]byte(v))
	if len(v) != 43 || c != base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Fatalf("verifier %q challenge %q", v, c)
	}
}
