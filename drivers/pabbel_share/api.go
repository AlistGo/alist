package pabbel_share

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

type item struct {
	ID         json.Number `json:"id"`
	Name       string      `json:"name"`
	Type       string      `json:"type"`
	Size       int64       `json:"size"`
	StorageKey string      `json:"storage_key"`
	UpdatedAt  string      `json:"updated_at"`
}

type listing struct {
	Item     item   `json:"item"`
	Children []item `json:"children"`
}

var errLocked = errors.New("Pabbel Drive share requires a passcode")

func (d *PabbelShare) readShare(ctx context.Context, id string) (*listing, error) {
	endpoint := d.api
	if id != "" {
		endpoint += "?itemId=" + url.QueryEscape(id)
	}
	var data listing
	err := d.request(ctx, endpoint, &data)
	if errors.Is(err, errLocked) && d.Password != "" {
		// The passcode endpoint sets a cookie scoped to this mount's jar.
		if err = d.request(ctx, d.api+"/passcode", nil); err != nil {
			return nil, err
		}
		err = d.request(ctx, endpoint, &data)
	}
	if err != nil {
		return nil, err
	}
	if !itemPattern.MatchString(data.Item.ID.String()) || (id != "" && data.Item.ID.String() != id) || data.Item.Type == "" {
		return nil, errors.New("unexpected Pabbel Drive share response")
	}
	return &data, nil
}

func (d *PabbelShare) request(ctx context.Context, endpoint string, out *listing) error {
	method := http.MethodGet
	var body io.Reader
	if out == nil {
		method = http.MethodPost
		payload, err := json.Marshal(map[string]string{"passcode": d.Password})
		if err != nil {
			return err
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		// Don't include the private share URL in the storage status.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return fmt.Errorf("Pabbel Drive request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var failure struct{ Code string }
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&failure)
		switch failure.Code {
		case "share_passcode_required":
			return errLocked
		case "share_expired", "not_found":
			return errors.New("Pabbel Drive share expired or not found")
		case "share_restricted":
			return errors.New("Pabbel Drive share requires a signed-in account")
		}
		if out == nil && resp.StatusCode == http.StatusForbidden {
			return errors.New("invalid Pabbel Drive share passcode")
		}
		return fmt.Errorf("Pabbel Drive returned HTTP %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
