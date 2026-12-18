package vivo_cloud

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The vivo account web page (passport.vivo.com.cn) encrypts the parameters
// of its sign-in requests ("encVer 1_1_2"): a random 16-character AES key,
// AES-128-CBC with a fixed IV, hex output; the key itself is RSA (PKCS #1
// v1.5) encrypted with the page's public key. Answers may come back as
// "enc:" followed by hex encrypted with the same AES key.

var passportPublicKey = "MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAgF21fulwAZs3l6ru8M2fLPDO9Y4+0zOF0Dblz7nOmrGYGDIpcPwegNYLvpQrcFq2YjfCzVF+n1xd+k8hiYxdwggp9oiB9UCN4MLr+qOZXtWKxBJDQAOn3w+tu0SwGwKsONI+CDGtF5l5yfjAunTYwLduc3aqZjPmo2UXbGdGqrGbxPS5lY3/kZykce+i+txO7vYfJevHYyg5eaOGfpjN8/666L60mv+Xpqd272c3VcbjbYW5ZJCljhZnHR+cPeAyn6P5encb0afQhoyz0LnARiRP51C9Nv4avG/RbGgD2o4asbaEXJ6zPgDxRE4e34EkhGM46XcmmJeQSA54LSJ43QIDAQAB"

var passportIV = []byte("16-Bytes--String")

// passportClientID is the vivo account client the vivo Cloud web app signs
// in with.
const passportClientID = "131"

// passportRedirect is where that client returns after signing in.
const passportRedirect = "https://pc.vivo.com.cn/suite?origin=cloudWeb"

const userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

func passportKey() (*rsa.PublicKey, error) {
	der, err := base64.StdEncoding.DecodeString(passportPublicKey)
	if err != nil {
		return nil, err
	}
	key, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, err
	}
	pub, ok := key.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("vivo account public key is not RSA")
	}
	return pub, nil
}

// passportCipher is the AES key of one request.
type passportCipher struct {
	key    []byte
	encKey string
}

func newPassportCipher() (*passportCipher, error) {
	const digits = "0123456789abcdef"
	key := make([]byte, 16)
	for i := range key {
		n, err := rand.Int(rand.Reader, big.NewInt(16))
		if err != nil {
			return nil, err
		}
		key[i] = digits[n.Int64()]
	}
	pub, err := passportKey()
	if err != nil {
		return nil, err
	}
	enc, err := rsa.EncryptPKCS1v15(rand.Reader, pub, key)
	if err != nil {
		return nil, err
	}
	return &passportCipher{key: key, encKey: base64.StdEncoding.EncodeToString(enc)}, nil
}

func (c *passportCipher) encrypt(plain string) string {
	block, _ := aes.NewCipher(c.key)
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	data := append([]byte(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
	cipher.NewCBCEncrypter(block, passportIV).CryptBlocks(data, data)
	return hex.EncodeToString(data)
}

func (c *passportCipher) decrypt(hexText string) ([]byte, error) {
	data, err := hex.DecodeString(strings.TrimSpace(hexText))
	if err != nil || len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, errBadResponse
	}
	block, _ := aes.NewCipher(c.key)
	cipher.NewCBCDecrypter(block, passportIV).CryptBlocks(data, data)
	pad := int(data[len(data)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(data) {
		return nil, errBadResponse
	}
	return data[:len(data)-pad], nil
}

// encodeURIComponent matches JavaScript's, which the page uses to build the
// text it encrypts.
func encodeURIComponent(s string) string {
	return strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").
		Replace(url.QueryEscape(s))
}

type param struct{ key, value string }

// passportSession is one sign-in: its cookie jar holds the vivo account
// session between the requests.
type passportSession struct {
	client *http.Client
	jar    *cookiejar.Jar
}

func newPassportSession() *passportSession {
	jar, _ := cookiejar.New(nil)
	return &passportSession{
		jar: jar,
		client: &http.Client{
			Jar:     jar,
			Timeout: 20 * time.Second,
			// Sign-in answers are JSON; a redirect only sets cookies.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// call posts params encrypted, the way the vivo account page does, and
// returns the answer's code, message and data.
func (s *passportSession) call(ctx context.Context, path string, params []param) (envelope, error) {
	c, err := newPassportCipher()
	if err != nil {
		return envelope{}, err
	}
	now := time.Now().UnixMilli()
	nonce, err := rand.Int(rand.Reader, big.NewInt(1000))
	if err != nil {
		return envelope{}, err
	}
	sum := md5.Sum([]byte(strconv.FormatInt(now, 10) + nonce.String()))
	params = append(params,
		param{"countryCode", "CN"},
		param{"deviceType", "pc"},
		param{"timeStamp", strconv.FormatInt(now, 10)},
		param{"nounce", hex.EncodeToString(sum[:])},
		param{"locale", "zh_CN"},
		param{"authcookie", "1"},
		param{"e", "3"},
		param{"msminv", "26060500"},
	)
	parts := make([]string, len(params))
	for i, p := range params {
		parts[i] = p.key + "=" + encodeURIComponent(p.value)
	}
	form := url.Values{
		"encData": {c.encrypt(strings.Join(parts, "&"))},
		"encKey":  {c.encKey},
		"encVer":  {"1_1_2"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, passportBase+path, strings.NewReader(form.Encode()))
	if err != nil {
		return envelope{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Referer", passportBase+"/")
	req.Header.Set("Origin", passportBase)
	req.Header.Set("User-Agent", userAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return envelope{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return envelope{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return envelope{}, fmt.Errorf("vivo account sign-in answered HTTP %d", resp.StatusCode)
	}
	if rest, ok := bytes.CutPrefix(bytes.TrimSpace(body), []byte("enc:")); ok {
		if body, err = c.decrypt(string(rest)); err != nil {
			return envelope{}, err
		}
	}
	var e envelope
	if err := json.Unmarshal(body, &e); err != nil {
		return envelope{}, errBadResponse
	}
	return e, nil
}

// visit sends a request whose only purpose is the cookies it sets; the
// answer is ignored.
func (s *passportSession) visit(ctx context.Context, method, target string, form url.Values) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	}
	req.Header.Set("Referer", passportBase+"/")
	req.Header.Set("User-Agent", userAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
}

// cookieHeader returns the cookies the jar sends to the vivo Cloud API.
func (s *passportSession) cookieHeader() string {
	u, err := url.Parse(diskBase + "/")
	if err != nil {
		return ""
	}
	var parts []string
	for _, c := range s.jar.Cookies(u) {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}
