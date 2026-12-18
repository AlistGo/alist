package micloud

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net/url"
	"regexp"
	"sync/atomic"
)

// Xiaomi's public phone encryption key and framing for sendServiceLoginTicket.
const phonePublicKey = "MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQCYEVrK/4Mahiv0pUJgTybx4J9P5dUT/Y0PuwMbk+gMU+jrZnBiXGv6/hCH1avIhoBcE535F8nJQQN3UavZdFkYidsoXuEnat3+eVTp3FslyhRwIBDF09v4vDhRtxFOT+R7uH7h/mzmyA2/+lfIMWGIrffXprYizbV76+YQKhoqFQIDAQAB"

func encodePhone(phone string) (user, eui string, err error) {
	der, err := base64.StdEncoding.DecodeString(phonePublicKey)
	if err != nil {
		return "", "", err
	}
	public, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return "", "", err
	}
	key := []byte(rand.Text()[:aes.BlockSize])
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", "", err
	}
	padding := aes.BlockSize - len(phone)%aes.BlockSize
	payload := append([]byte(phone), bytes.Repeat([]byte{byte(padding)}, padding)...)
	cipher.NewCBCEncrypter(block, []byte("0102030405060708")).CryptBlocks(payload, payload)
	encode := base64.StdEncoding.EncodeToString
	sealed, err := rsa.EncryptPKCS1v15(rand.Reader, public.(*rsa.PublicKey), []byte(encode(key)))
	if err != nil {
		return "", "", err
	}
	return encode(payload), encode(sealed) + "." + encode([]byte("user")), nil
}

type SMSLogin struct {
	accountFlow
	phone      string
	params     url.Values
	Cooldown   int
	CodeLength int
	used       atomic.Bool
}

var (
	mainlandNumber = regexp.MustCompile("^1[3-9][0-9]{9}$")
	smsCode        = regexp.MustCompile("^[0-9]{4,8}$")
	errSMS         = errors.New("Xiaomi SMS verification failed: check the code or use QR sign-in")
)

// Send once, only after the user explicitly requests a code. A challenge
// requires the official Xiaomi account flow and must not trigger a resend.
func StartSMSLogin(ctx context.Context, phone string) (*SMSLogin, error) {
	if !mainlandNumber.MatchString(phone) {
		return nil, errors.New("enter an 11-digit mainland China mobile number")
	}
	s := &SMSLogin{accountFlow: accountFlow{client: newClient()}, phone: phone}
	params, err := s.beginLogin(ctx)
	if err != nil {
		return nil, err
	}
	s.params = params
	user, eui, err := encodePhone(phone)
	if err != nil {
		return nil, err
	}
	form := url.Values{"sid": {"i.mi.com"}, "user": {user}, "captCode": {""}}
	resp, err := s.request(ctx, accountURL+"/pass/sendServiceLoginTicket", form, eui)
	if err != nil {
		return nil, err
	}
	if *resp.Code != 0 {
		return nil, errors.New("Xiaomi could not send the code: try again later or use QR sign-in")
	}
	s.Cooldown = resp.Data.WT
	if s.Cooldown <= 0 {
		s.Cooldown = 60
	}
	s.CodeLength = resp.Data.VCodeLen
	if s.CodeLength < 4 || s.CodeLength > 8 {
		s.CodeLength = 6
	}
	return s, nil
}

func (s *SMSLogin) Verify(ctx context.Context, code string) (Credentials, error) {
	if !s.validCode(code) || s.used.Swap(true) {
		return Credentials{}, errSMS
	}
	if err := s.checkCode(ctx, code); err != nil {
		return Credentials{}, err
	}
	return s.signIn(ctx, code)
}

func (s *SMSLogin) validCode(code string) bool {
	return smsCode.MatchString(code) && len(code) == s.CodeLength
}

// checkCode asks Xiaomi whether the code is right. It does not sign in.
func (s *SMSLogin) checkCode(ctx context.Context, code string) error {
	check, err := s.request(ctx, accountURL+"/pass/phoneInfo", url.Values{
		"sid": {"i.mi.com"}, "user": {s.phone}, "ticket": {code}, "policyName": {"miaccount"},
	}, "")
	if err != nil {
		return err
	}
	if *check.Code != 0 || check.Data.Status != 2 {
		return errSMS
	}
	return nil
}

// signIn exchanges a checked code for the account and cloud credentials.
func (s *SMSLogin) signIn(ctx context.Context, code string) (Credentials, error) {
	params := s.params
	params.Set("user", s.phone)
	params.Set("ticket", code)
	params.Set("_json", "true")
	auth, err := s.request(ctx, accountURL+"/pass/serviceLoginTicketAuth", params, "")
	if err != nil {
		return Credentials{}, err
	}
	if *auth.Code != 0 {
		return Credentials{}, errSMS
	}
	return s.complete(ctx, auth)
}
