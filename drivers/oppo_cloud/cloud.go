package oppo_cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"time"
)

const cloudCheckScene = "99iz97hes27iuqvCGajf" // OPPO Cloud CLOUD_CHECK scene

var errUntrustedDevice = errors.New("OPPO Cloud has not trusted this browser yet: edit the storage and sign in again, then enter the account password")

type cloudStatus struct {
	Valid         bool `json:"valid"`
	TrustedDevice bool `json:"trustedDevice"`
}

func cloudDeviceStatus(ctx context.Context, client *http.Client, jar http.CookieJar) (cloudStatus, error) {
	var st cloudStatus
	err := cloudJSONPost(ctx, client, jar, "/ucweb/token/v1/status", map[string]any{
		"timestamp": time.Now().UnixMilli(),
		"nonce":     rand.IntN(1000000),
		"brand":     brand,
	}, &st)
	return st, err
}

func (s *signIn) grantCloudTicket(ctx context.Context) (string, error) {
	var ticket string
	if err := s.cloudEncryptPost(ctx, "/ucweb/verification/ticket/v1/grant", map[string]any{
		"timestamp": time.Now().UnixMilli(),
		"nonce":     rand.IntN(1000000),
		"sceneId":   cloudCheckScene,
	}, &ticket); err != nil {
		return "", err
	}
	if ticket == "" {
		return "", errors.New("OPPO Cloud sent no device-trust ticket")
	}
	return ticket, nil
}

func (s *signIn) validateCloudTicket(ctx context.Context, ticket string) error {
	var data json.RawMessage
	if err := s.cloudEncryptPost(ctx, "/ucweb/verification/ticket/v1/validate", map[string]any{
		"timestamp": time.Now().UnixMilli(),
		"nonce":     rand.IntN(1000000),
		"sceneId":   cloudCheckScene,
		"ticket":    ticket,
	}, &data); err != nil {
		return err
	}
	st, err := cloudDeviceStatus(ctx, s.client, s.jar)
	if err != nil {
		return err
	}
	if !st.Valid || !st.TrustedDevice {
		return errors.New("OPPO Cloud accepted the extra verification but still does not trust this browser")
	}
	return nil
}

func (s *signIn) needsCloudTrust(ctx context.Context) (bool, error) {
	st, err := cloudDeviceStatus(ctx, s.client, s.jar)
	if err != nil {
		return false, err
	}
	return st.Valid && !st.TrustedDevice, nil
}

func cloudJSONPost(ctx context.Context, client *http.Client, jar http.CookieJar, path string, body map[string]any, out any) error {
	plain, err := json.Marshal(withCloudAuth(jar, body))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, restBase+path, bytes.NewReader(plain))
	if err != nil {
		return err
	}
	setWebHeaders(req.Header)
	req.Header.Set("Content-Type", "application/json;charset=UTF-8")
	return readCloudAnswer(client, req, nil, out)
}

func (s *signIn) cloudEncryptPost(ctx context.Context, path string, body map[string]any, out any) error {
	env, err := newCloudEnvelope()
	if err != nil {
		return err
	}
	plain, err := json.Marshal(withCloudAuth(s.jar, body))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, restBase+path, bytes.NewReader([]byte(env.seal(plain))))
	if err != nil {
		return err
	}
	setWebHeaders(req.Header)
	req.Header.Set("Content-Type", "application/json")
	return readCloudAnswer(s.client, req, env, out)
}

func withCloudAuth(jar http.CookieJar, body map[string]any) map[string]any {
	out := make(map[string]any, len(body)+2)
	for k, v := range body {
		out[k] = v
	}
	if key := cookieValue(jar, tokenKey); key != "" {
		out[tokenKey] = key
		out["ctoken"] = ctoken(key)
	}
	return out
}

func readCloudAnswer(client *http.Client, req *http.Request, env *cloudEnvelope, out any) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("OPPO Cloud answered HTTP %d", resp.StatusCode)
	}
	answer := raw
	if trimmed := bytes.TrimSpace(raw); env != nil && len(trimmed) > 0 && trimmed[0] != '{' {
		if answer, err = env.open(trimmed); err != nil {
			return errors.New("OPPO Cloud sent an unreadable answer")
		}
	}
	var res struct {
		Code   flexString      `json:"code"`
		ErrMsg string          `json:"errmsg"`
		Data   json.RawMessage `json:"data"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(answer, &res); err != nil {
		return errors.New("OPPO Cloud sent an unexpected answer")
	}
	if res.Code != "200" {
		msg := res.ErrMsg
		if msg == "" && res.Error != nil {
			msg = res.Error.Message
		}
		return &apiError{Code: string(res.Code), Message: msg}
	}
	if out == nil || len(res.Data) == 0 || string(res.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(res.Data, out); err != nil {
		return errors.New("OPPO Cloud sent an unexpected answer")
	}
	return nil
}
