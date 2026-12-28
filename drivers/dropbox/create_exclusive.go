package dropbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/model"
)

func (d *Dropbox) CanCreateExclusive() bool {
	return d.contentBase != "" && d.RootNamespaceId != "" && d.AccessToken != ""
}
func (d *Dropbox) SupportsExclusiveFile(name string, size int64) bool {
	return size >= 0 && size <= 16<<20 && name != "" && len(name) <= 255 && utf8.ValidString(name) && strings.TrimSpace(name) == name && !strings.HasSuffix(name, ".") && !strings.ContainsAny(name, "/\\:*?\"<>|\x00\r\n")
}

// Dropbox requires non-ASCII JSON in headers to use Unicode escapes, including surrogate pairs.
func dropboxHeader(raw []byte) string {
	var b strings.Builder
	for _, r := range string(raw) {
		if r < 127 {
			b.WriteRune(r)
			continue
		}
		for _, u := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&b, "\\u%04x", u)
		}
	}
	return b.String()
}

func (d *Dropbox) CreateExclusive(ctx context.Context, dir model.Obj, name string, data []byte) error {
	if !d.CanCreateExclusive() || !dir.IsDir() || !d.SupportsExclusiveFile(name, int64(len(data))) {
		return errors.New("invalid Dropbox target")
	}
	parent := dir.GetPath()
	if parent != "" && (!path.IsAbs(parent) || path.Clean(parent) != parent) {
		return errors.New("invalid Dropbox parent")
	}
	target := path.Join("/", parent, name)
	args, err := json.Marshal(map[string]any{"path": target, "mode": "add", "autorename": false, "strict_conflict": true})
	if err != nil {
		return err
	}
	root, err := json.Marshal(map[string]string{".tag": "root", "root": d.RootNamespaceId})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.contentBase+"/2/files/upload", bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+d.AccessToken)
	req.Header.Set("Dropbox-API-Arg", dropboxHeader(args))
	req.Header.Set("Dropbox-API-Path-Root", dropboxHeader(root))
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if base.HttpClient != nil {
		client.Transport = base.HttpClient.Transport
		client.Timeout = base.HttpClient.Timeout
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("Dropbox create returned HTTP %d", res.StatusCode)
	}
	var receipt File
	if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&receipt) != nil || receipt.ID == "" || receipt.Rev == "" || receipt.Name != name || receipt.Size != len(data) || !strings.EqualFold(receipt.PathDisplay, target) {
		return errors.New("unconfirmed Dropbox upload")
	}
	return nil
}
