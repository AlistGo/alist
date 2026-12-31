// Package exclusive implements bounded uploads that cannot replace a file.
// Signed upload URLs are used without the account token or automatic redirects.
package exclusive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/driver"
)

var ErrInvalid = errors.New("exclusive upload could not be verified")

func ValidFile(name string, size int64) bool {
	return size > 0 && size <= 16<<20 && validName(name)
}

func validName(name string) bool {
	return len(name) > 0 && len(name) <= 255 && strings.TrimSpace(name) == name &&
		!strings.HasSuffix(name, ".") && !strings.ContainsAny(name, `\/:*?"<>|`) && !strings.ContainsFunc(name, unicode.IsControl)
}

func CheckStatus(status int) error {
	switch status {
	case 409, 412:
		return os.ErrExist
	case 200, 201:
		return nil
	default:
		return ErrInvalid
	}
}

// Put sends one bounded part. The response has to be a final success. In
// particular, a 202 from Graph means that bytes are still outstanding.
func Put(ctx context.Context, endpoint string, data []byte, headers http.Header) ([]byte, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, ErrInvalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, driver.NewLimitedUploadStream(ctx, bytes.NewReader(data)))
	if err != nil {
		return nil, ErrInvalid
	}
	req.ContentLength = int64(len(data))
	req.Header = headers
	client := *base.HttpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, ErrInvalid
	}
	defer resp.Body.Close()
	if err = CheckStatus(resp.StatusCode); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}
