package exclusive

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/alist-org/alist/v3/drivers/base"
)

// Always use a new upload session, even for small files. A simple PUT to
// /content would replace the current file. Do not PATCH by path afterwards.
func Graph(ctx context.Context, endpoint, token, name string, data []byte) error {
	if !ValidFile(name, int64(len(data))) || token == "" {
		return ErrInvalid
	}
	res, err := base.NoRedirectClient.R().SetContext(ctx).SetAuthToken(token).
		SetBody(base.Json{"item": base.Json{"name": name, "@microsoft.graph.conflictBehavior": "fail"}}).
		Post(endpoint + "/createUploadSession")
	if err != nil {
		return ErrInvalid
	}
	if err = CheckStatus(res.StatusCode()); err != nil {
		return err
	}
	var session struct {
		URL string `json:"uploadUrl"`
	}
	if json.Unmarshal(res.Body(), &session) != nil || session.URL == "" {
		return ErrInvalid
	}
	header := http.Header{}
	header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)))
	body, err := Put(ctx, session.URL, data, header)
	if err != nil {
		return err
	}
	var result struct {
		ID, Name string
		Size     int64
	}
	if json.Unmarshal(body, &result) != nil || result.ID == "" || result.Name != name || result.Size != int64(len(data)) {
		return ErrInvalid
	}
	return nil
}
