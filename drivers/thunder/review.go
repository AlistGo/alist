package thunder

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/pkg/utils"
)

// Xunlei's sign-in review ("review_panel"). The core login answers with a
// credit key and a review page; once the account owner passes the review
// (usually an SMS code), the credit key signs in.
//
// The review page (i.xunlei.com/xlcaptcha/vertifyPhone.html, opened through
// xlcaptcha/android.html and reviewCb in a browser) makes three calls, which
// the driver makes itself so the code can be typed on the storage page:
//
//	GET  {host}/xluser.core.login/v3/sendsms   -> token (and maybe a new credit key)
//	POST {host}/xluser.core.login/v3/checksms  -> blogresult and securitytoken cookies
//	GET  {host}/credit/v1/report               -> the credit key that passed the review
//
// When this does not work, the page falls back to the documented manual
// steps: run reviewCb(...) on xlcaptcha/android.html and paste the credit key
// printed in the browser console.

// reviewConsolePage is where reviewCb runs in a browser.
const reviewConsolePage = "https://i.xunlei.com/xlcaptcha/android.html"

// smsEventLogin is the SMS event of the sign-in review.
const smsEventLogin = "34"

// reviewHost is the account host the review calls; the page uses
// xluser-ssl.<domain> unless the review names another one.
var reviewHost = "https://xluser-ssl.xunlei.com"

// reviewData is what the review page needs; reviewCb takes it as JSON.
type reviewData struct {
	CreditKey  string `json:"creditkey"`
	ReviewURL  string `json:"reviewurl"`
	DeviceID   string `json:"deviceid"`
	DeviceSign string `json:"devicesign"`
}

// consoleCommand is the command the documented manual steps run in the
// browser console of reviewConsolePage.
func (r reviewData) consoleCommand() string {
	b, _ := json.Marshal(r)
	return "reviewCb(" + string(b) + ")"
}

// reviewSMS runs the SMS review without a browser.
type reviewSMS struct {
	data   reviewData
	client *http.Client
	host   string
	params url.Values // the review page parameters (mobile, userID, appid, ...)
	token  string     // from sendsms, needed by checksms
	sentAt time.Time
}

// newReviewSMS returns nil when the review is not an SMS review the driver
// can run (an image captcha page, say).
func newReviewSMS(data reviewData, client *http.Client) *reviewSMS {
	u, err := url.Parse(data.ReviewURL)
	if err != nil {
		return nil
	}
	q := u.Query()
	if q.Get("mobile") == "" || q.Get("userID") == "" || q.Get("appid") == "" {
		return nil
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	return &reviewSMS{data: data, client: client, host: reviewHost, params: q}
}

// phone is the masked number the code goes to, as Xunlei shows it.
func (r *reviewSMS) phone() string { return r.params.Get("mobile") }

// base is what every review call carries: the page's fixed fields, then the
// review page parameters, with deviceid sent as devicesign.
func (r *reviewSMS) base() url.Values {
	v := url.Values{}
	for k, s := range map[string]string{
		"deviceModel": "NONE", "deviceName": "NONE", "OSVersion": "NONE",
		"provideNname": "NONE", "netWorkType": "NONE", "providerName": "NONE",
		"protocolVersion": "301", "platformVersion": "1", "fromPlatformVersion": "1",
		"sdkVersion": "1.0", "timestamp": strconv.FormatInt(time.Now().UnixMilli(), 10),
		"devicesign": r.data.DeviceSign,
	} {
		v.Set(k, s)
	}
	for k, s := range r.params {
		if k == "deviceid" {
			v.Set("devicesign", s[0])
			continue
		}
		v[k] = s
	}
	return v
}

func (r *reviewSMS) csrfToken() string {
	id := r.data.DeviceSign
	if len(id) > 32 {
		id = id[:32]
	}
	return utils.GetMD5EncodeStr(id)
}

// cookies are the ones reviewCb sets for the review page.
func (r *reviewSMS) cookies(req *http.Request) {
	req.AddCookie(&http.Cookie{Name: "creditkey", Value: r.data.CreditKey})
	req.AddCookie(&http.Cookie{Name: "deviceid", Value: r.data.DeviceSign})
}

type reviewResp struct {
	ErrorCode     json.Number `json:"errorCode"`
	Error         string      `json:"error"`
	ErrorDesc     string      `json:"error_description"`
	Code          json.Number `json:"code"`
	Msg           string      `json:"msg"`
	Token         string      `json:"token"`
	CreditKey     string      `json:"creditkey"`
	SecurityToken string      `json:"securitytoken"`
}

func (e reviewResp) message() string {
	for _, s := range []string{e.ErrorDesc, e.Msg, e.Error} {
		if s != "" {
			return s
		}
	}
	return "error " + e.ErrorCode.String() + e.Code.String()
}

// get calls a JSONP endpoint the way the page does (jQuery adds a callback).
func (r *reviewSMS) get(path string, q url.Values) (reviewResp, error) {
	q.Set("callback", "jQuery"+strconv.FormatInt(time.Now().UnixNano(), 10))
	req, err := http.NewRequest(http.MethodGet, r.host+path+"?"+q.Encode(), nil)
	if err != nil {
		return reviewResp{}, err
	}
	return r.do(req)
}

func (r *reviewSMS) do(req *http.Request) (reviewResp, error) {
	r.cookies(req)
	res, err := r.client.Do(req)
	if err != nil {
		return reviewResp{}, err
	}
	defer res.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(res.Body); err != nil {
		return reviewResp{}, err
	}
	return readAnswer(res.StatusCode, buf.Bytes(), res.Cookies())
}

// readAnswer takes the answer from the body, JSON or callback({...}), or,
// when the body is empty, from the cookies: for the web platform without a
// callback (and for the form posts of the page), Xunlei sets the fields as
// cookies, with the error code as blogresult.
func readAnswer(status int, body []byte, cookies []*http.Cookie) (reviewResp, error) {
	var out reviewResp
	if start, end := bytes.IndexByte(body, '{'), bytes.LastIndexByte(body, '}'); start >= 0 && end > start {
		return out, json.Unmarshal(body[start:end+1], &out)
	}
	found := false
	for _, c := range cookies {
		v := strings.Trim(c.Value, "\"")
		switch c.Name {
		case "blogresult":
			out.ErrorCode = json.Number(v)
		case "token":
			out.Token = v
		case "securitytoken":
			out.SecurityToken = v
		case "creditkey":
			out.CreditKey = v
		case "error_description":
			out.ErrorDesc = v
		default:
			continue
		}
		found = true
	}
	if !found || out.ErrorCode == "" {
		return out, fmt.Errorf("unexpected answer from Xunlei (HTTP %d): %.100s", status, body)
	}
	return out, nil
}

// send asks Xunlei to text the code.
func (r *reviewSMS) send() error {
	q := r.base()
	q.Set("csrf_token", r.csrfToken())
	q.Set("smsEvent", smsEventLogin)
	q.Set("creditkey", r.data.CreditKey)
	resp, err := r.get("/xluser.core.login/v3/sendsms", q)
	if err != nil {
		return err
	}
	if resp.CreditKey != "" {
		r.data.CreditKey = resp.CreditKey
	}
	if resp.ErrorCode.String() != "0" || resp.Token == "" {
		return fmt.Errorf("Xunlei did not send the code: %s", resp.message())
	}
	r.token, r.sentAt = resp.Token, time.Now()
	return nil
}

// check verifies the code and returns the credit key that passed the review.
func (r *reviewSMS) check(code string) (string, error) {
	if r.token == "" {
		return "", errors.New("request a code first")
	}
	fields := r.base()
	fields.Set("smsEvent", smsEventLogin)
	fields.Set("token", r.token)
	fields.Set("smsCode", code)
	fields.Set("creditkey", r.data.CreditKey)
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for k, vs := range fields {
		for _, v := range vs {
			_ = w.WriteField(k, v)
		}
	}
	_ = w.Close()
	req, err := http.NewRequest(http.MethodPost, r.host+"/xluser.core.login/v3/checksms", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	ans, err := r.do(req)
	if err != nil {
		return "", err
	}
	result, security := ans.ErrorCode.String(), ans.SecurityToken
	if result != "0" {
		return "", fmt.Errorf("Xunlei rejected the code: %s", ans.message())
	}

	q := url.Values{}
	q.Set("csrf_token", r.csrfToken())
	q.Set("deviceid", r.data.DeviceSign)
	q.Set("creditkey", r.data.CreditKey)
	q.Set("type", "sms")
	q.Set("scene", smsEventLogin)
	q.Set("userid", r.params.Get("userID"))
	q.Set("data", security)
	q.Set("result", result)
	q.Set("appid", r.params.Get("appid"))
	resp, err := r.get("/credit/v1/report", q)
	if err != nil {
		return "", err
	}
	if resp.Code.String() != "200" || resp.CreditKey == "" {
		return "", fmt.Errorf("Xunlei did not confirm the review: %s", resp.message())
	}
	return resp.CreditKey, nil
}

// maskPhone keeps what Xunlei already masks, and masks a full number.
func maskPhone(s string) string {
	if strings.Contains(s, "*") || len(s) < 7 {
		return s
	}
	return s[:3] + "****" + s[len(s)-4:]
}
