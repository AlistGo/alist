package _189_tv

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/google/uuid"
)

const (
	apiURL    = "https://api.cloud.189.cn"
	appKey    = "600100885"
	appSecret = "fe5734c74c2f96a38157f420b32dc995"
	userAgent = "EcloudTV/6.5.5 (PJX110; unknown; home02) Android/35"
)

func clientSuffix() map[string]string {
	return map[string]string{
		"clientType": "FAMILY_TV", "version": "6.5.5", "channelId": "home02",
		"clientSn": "unknown", "model": "PJX110", "osFamily": "Android",
		"osVersion": "35", "networkAccessMode": "WIFI", "telecomsOperator": "46011",
	}
}

func signature(secret, data string) string {
	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write([]byte(data))
	return strings.ToUpper(hex.EncodeToString(mac.Sum(nil)))
}

func (d *Cloud189TV) appRequest(ctx context.Context, path string, callback base.ReqCallback, result any) error {
	timestamp := strconv.FormatInt(time.Now().UnixMilli(), 10)
	r := d.client.R().SetContext(ctx).SetQueryParams(clientSuffix()).SetHeaders(map[string]string{
		"Accept": "application/json;charset=UTF-8", "User-Agent": userAgent,
		"Timestamp": timestamp, "AppKey": appKey, "X-Request-ID": uuid.NewString(),
		"AppSignature": signature(appSecret, fmt.Sprintf("AppKey=%s&Operate=GET&RequestURI=%s&Timestamp=%s", appKey, path, timestamp)),
	})
	if callback != nil {
		callback(r)
	}
	resp, err := r.Get(apiURL + path)
	if err != nil {
		return transportError(err)
	}
	err = decodeResponse(resp.Body(), resp.StatusCode(), result)
	var apiErr *RespErr
	if d.AccessToken != "" && errors.As(err, &apiErr) {
		for _, message := range []*string{&apiErr.ResMessage, &apiErr.Message, &apiErr.Msg, &apiErr.ErrorMsg} {
			*message = strings.ReplaceAll(*message, d.AccessToken, "[redacted]")
		}
	}
	return err
}

// net/http includes request URLs in transport errors. Signed query parameters
// and access tokens must not end up in storage status or initialization logs.
func transportError(err error) error {
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		copy := *requestErr
		if u, parseErr := url.Parse(copy.URL); parseErr == nil {
			u.RawQuery, u.Fragment, u.User = "", "", nil
			copy.URL = u.String()
		}
		copy.Err = transportError(copy.Err)
		return &copy
	}
	return err
}

func sessionHeaders(session *sessionInfo, fullURL, method string, family bool) (map[string]string, error) {
	u, err := url.Parse(fullURL)
	if err != nil {
		return nil, err
	}
	key, secret := session.SessionKey, session.SessionSecret
	if family {
		key, secret = session.FamilySessionKey, session.FamilySessionSecret
	}
	if key == "" || secret == "" {
		return nil, fmt.Errorf("189 TV session is missing")
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	return map[string]string{
		"Date": date, "SessionKey": key, "X-Request-ID": uuid.NewString(),
		"Signature": signature(secret, fmt.Sprintf("SessionKey=%s&Operate=%s&RequestURI=%s&Date=%s", key, method, u.EscapedPath(), date)),
	}, nil
}

func (d *Cloud189TV) signatureHeaders(ctx context.Context, fullURL, method string, family bool) (map[string]string, error) {
	d.sessionMu.Lock()
	session := d.session
	d.sessionMu.Unlock()
	if session == nil {
		return nil, fmt.Errorf("189 TV is not logged in")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return sessionHeaders(session, fullURL, method, family)
}

func (d *Cloud189TV) request(ctx context.Context, fullURL, method string, callback base.ReqCallback, result any, family bool) ([]byte, error) {
	d.sessionMu.Lock()
	session := d.session
	d.sessionMu.Unlock()
	if session == nil {
		return nil, fmt.Errorf("189 TV is not logged in")
	}
	// A fresh session can replace an expired one once for this operation. A
	// second rejection belongs to the caller, rather than another login loop.
	for attempt := 0; attempt < 2; attempt++ {
		headers, err := sessionHeaders(session, fullURL, method, family)
		if err != nil {
			return nil, err
		}
		r := d.client.R().SetContext(ctx).SetQueryParams(clientSuffix()).SetHeaders(headers).
			SetHeader("Accept", "application/json;charset=UTF-8").SetHeader("User-Agent", userAgent)
		if callback != nil {
			callback(r)
		}
		resp, err := r.Execute(method, fullURL)
		if err != nil {
			return nil, transportError(err)
		}
		err = decodeResponse(resp.Body(), resp.StatusCode(), result)
		var apiErr *RespErr
		if attempt == 0 && errors.As(err, &apiErr) && apiErr.expired() {
			session, err = d.refreshSession(ctx, session)
			if err != nil {
				return nil, err
			}
			continue
		}
		return resp.Body(), err
	}
	panic("unreachable")
}

// The service returns JSON or XML errors, including inside HTTP 200 responses.
type RespErr struct {
	ResCode    any    `json:"res_code" xml:"res_code"`
	ResMessage string `json:"res_message" xml:"res_message"`
	Code       string `json:"code" xml:"code"`
	Message    string `json:"message" xml:"message"`
	Msg        string `json:"msg" xml:"msg"`
	ErrorCode  string `json:"errorCode" xml:"errorCode"`
	ErrorMsg   string `json:"errorMsg" xml:"errorMsg"`
	Error_     string `json:"error" xml:"error"`
}

func (e *RespErr) errorCode() string {
	for _, code := range []string{fmt.Sprint(e.ResCode), e.Code, e.ErrorCode, e.Error_} {
		if code != "" && code != "<nil>" && code != "0" && code != "SUCCESS" {
			return code
		}
	}
	return ""
}

func (e *RespErr) Error() string {
	for _, message := range []string{e.ResMessage, e.Message, e.Msg, e.ErrorMsg} {
		if message != "" {
			return fmt.Sprintf("189 TV: %s: %s", e.errorCode(), message)
		}
	}
	return "189 TV: " + e.errorCode()
}

func (e *RespErr) expired() bool {
	for _, code := range []string{fmt.Sprint(e.ResCode), e.Code, e.ErrorCode, e.Error_} {
		if code == "InvalidSessionKey" {
			return true
		}
	}
	for _, message := range []string{e.Message, e.ResMessage, e.Msg, e.ErrorMsg} {
		if strings.Contains(message, "userSessionBO is null") {
			return true
		}
	}
	return false
}

func decodeResponse(body []byte, status int, result any) error {
	trimmed := strings.TrimSpace(string(body))
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "<") {
		return fmt.Errorf("invalid 189 TV response (HTTP %d): expected JSON object or XML", status)
	}
	var apiErr RespErr
	var unmarshal func([]byte, any) error
	if strings.HasPrefix(trimmed, "<") {
		unmarshal = xml.Unmarshal
	} else {
		unmarshal = json.Unmarshal
	}
	if err := unmarshal(body, &apiErr); err != nil {
		return fmt.Errorf("invalid 189 TV response (HTTP %d): %w", status, err)
	}
	if apiErr.errorCode() != "" {
		return &apiErr
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("189 TV returned HTTP %d", status)
	}
	if result != nil {
		if err := unmarshal(body, result); err != nil {
			return fmt.Errorf("decode 189 TV response: %w", err)
		}
	}
	return nil
}
