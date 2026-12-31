package oppo_cloud

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
)

// The OPPO Cloud web pages wrap request bodies in "digital envelopes": a
// random AES key and IV, each encrypted with a public key that ships in the
// page scripts, followed by the AES-encrypted JSON. The answer is encrypted
// with the same key and IV. Two variants are in use:
//
//   - id.heytap.com (the HeyTap account pages): RSA-OAEP/SHA-1 (1024 bit),
//     AES-128-CTR, key and IV are 16 random characters.
//   - cloud.oppo.com: RSA PKCS #1 v1.5 (512 bit), AES-128-CBC/PKCS #7, the
//     RSA input is the Base64 of the 16 random characters.

var (
	// heytapPublicKey and cloudPublicKey are variables so tests can swap in
	// keys they can decrypt with.
	heytapPublicKey = "MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDpgSW5VkZ6/xvh+wMXezrOokNdiupuvuMj4RVJy44byWDupl4H37z907A26RVdFzMeyLUQB4rsDIaXdxCODlljWW+/K96uF5MsDtOFUBw7VlOclIjcYTv/YDQEul8JoXoOuy1Yf3b5sbTpTuVTcl97tAuLJ8PoGe2K7N3B1eUQqQIDAQAB"
	cloudPublicKey  = "MFwwDQYJKoZIhvcNAQEBBQADSwAwSAJBAKMjoNhKnpqt47eBRdaccgOlCYqkBIvqBzLkRTakY8/3Bz79EYcmpd3LJ61KoougpkYEGTNZ/pfEisXNKoG+uC8CAwEAAQ=="
)

// The HeyTap account pages sign each request body (before encryption) with
// these values from their scripts.
const (
	heytapSignKey    = "4iAEb620alQ8s8c8ss8o0K8sS"
	heytapSignSecret = "80620774fE983aab1E8C564e3f213b62"
)

const keyAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

func randomString(n int, alphabet string) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

func randomHex(n int) string {
	b := make([]byte, n/2)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func parsePublicKey(b64 string) (*rsa.PublicKey, error) {
	der, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	key, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, err
	}
	pub, ok := key.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("not an RSA public key")
	}
	return pub, nil
}

// encryptPKCS1v15 is RSA PKCS #1 v1.5 encryption written out, because the
// standard library refuses the 512-bit key of cloud.oppo.com. It only hides
// the random envelope key the way the OPPO web page does.
func encryptPKCS1v15(pub *rsa.PublicKey, msg []byte) ([]byte, error) {
	k := (pub.N.BitLen() + 7) / 8
	if len(msg) > k-11 {
		return nil, errors.New("message too long for RSA key")
	}
	em := make([]byte, k)
	em[1] = 2
	ps := em[2 : k-len(msg)-1]
	if _, err := rand.Read(ps); err != nil {
		return nil, err
	}
	for i := range ps {
		for ps[i] == 0 {
			if _, err := rand.Read(ps[i : i+1]); err != nil {
				return nil, err
			}
		}
	}
	copy(em[k-len(msg):], msg)
	c := new(big.Int).Exp(new(big.Int).SetBytes(em), big.NewInt(int64(pub.E)), pub.N)
	return c.FillBytes(make([]byte, k)), nil
}

// heytapEnvelope encrypts request bodies for id.heytap.com.
type heytapEnvelope struct {
	key, iv []byte
	header  string // "rsa(key).rsa(iv)."
}

func newHeytapEnvelope() (*heytapEnvelope, error) {
	pub, err := parsePublicKey(heytapPublicKey)
	if err != nil {
		return nil, err
	}
	e := &heytapEnvelope{key: []byte(randomString(16, keyAlphabet+"ABCDEFGHIJKLMNOPQRSTUVWXYZ")), iv: []byte(randomString(16, keyAlphabet+"ABCDEFGHIJKLMNOPQRSTUVWXYZ"))}
	ek, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, pub, e.key, nil)
	if err != nil {
		return nil, err
	}
	ei, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, pub, e.iv, nil)
	if err != nil {
		return nil, err
	}
	e.header = base64.StdEncoding.EncodeToString(ek) + "." + base64.StdEncoding.EncodeToString(ei) + "."
	return e, nil
}

func (e *heytapEnvelope) ctr(b []byte) []byte {
	block, err := aes.NewCipher(e.key)
	if err != nil {
		panic(err)
	}
	out := make([]byte, len(b))
	cipher.NewCTR(block, e.iv).XORKeyStream(out, b)
	return out
}

func (e *heytapEnvelope) seal(plain []byte) string {
	return e.header + base64.StdEncoding.EncodeToString(e.ctr(plain))
}

func (e *heytapEnvelope) open(body []byte) ([]byte, error) {
	ct, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(body)))
	if err != nil {
		return nil, err
	}
	return e.ctr(ct), nil
}

// heytapSign is the X-Sign header: HMAC-SHA1 over the MD5 of the plain body.
func heytapSign(plain []byte, requestTime string) string {
	sum := md5.Sum(plain)
	msg := "requestBody=" + hex.EncodeToString(sum[:]) + "&requestTime=" + requestTime + "&signAlgorithm=HMAC1_SK" + heytapSignKey
	mac := hmac.New(sha1.New, []byte(heytapSignSecret))
	mac.Write([]byte(msg))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// cloudEnvelope encrypts request bodies for cloud.oppo.com.
type cloudEnvelope struct {
	key, iv []byte
	header  string
}

func newCloudEnvelope() (*cloudEnvelope, error) {
	pub, err := parsePublicKey(cloudPublicKey)
	if err != nil {
		return nil, err
	}
	e := &cloudEnvelope{key: []byte(randomString(16, keyAlphabet)), iv: []byte(randomString(16, keyAlphabet))}
	var parts []string
	for _, v := range [][]byte{e.key, e.iv} {
		c, err := encryptPKCS1v15(pub, []byte(base64.StdEncoding.EncodeToString(v)))
		if err != nil {
			return nil, err
		}
		parts = append(parts, base64.StdEncoding.EncodeToString(c))
	}
	e.header = parts[0] + "." + parts[1] + "."
	return e, nil
}

func (e *cloudEnvelope) seal(plain []byte) string {
	block, err := aes.NewCipher(e.key)
	if err != nil {
		panic(err)
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	data := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(data))
	cipher.NewCBCEncrypter(block, e.iv).CryptBlocks(out, data)
	return e.header + base64.StdEncoding.EncodeToString(out)
}

func (e *cloudEnvelope) open(body []byte) ([]byte, error) {
	ct, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(body)))
	if err != nil {
		return nil, err
	}
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("bad encrypted answer")
	}
	block, err := aes.NewCipher(e.key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, e.iv).CryptBlocks(out, ct)
	pad := int(out[len(out)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(out) {
		return nil, errors.New("bad encrypted answer")
	}
	return out[:len(out)-pad], nil
}

// ctoken is the "time33" hash of the TOKENKEY cookie the web page sends
// along with it.
func ctoken(tokenKey string) string {
	h := int32(5381)
	for _, c := range []byte(tokenKey) {
		h += h<<5 + int32(c)
	}
	return big.NewInt(int64(h & 0x7fffffff)).String()
}

const pkceAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"

// newPKCE returns a code verifier and its S256 challenge.
func newPKCE() (verifier, challenge string) {
	verifier = randomString(43, pkceAlphabet)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}
