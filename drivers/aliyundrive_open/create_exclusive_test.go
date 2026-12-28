package aliyundrive_open

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/require"
)

type createTransport struct {
	t    *testing.T
	step int
	stop string
}

func (tr *createTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t := tr.t
	tr.step++
	defer req.Body.Close()
	b, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	code := 200
	body := ""
	switch tr.step {
	case 1:
		require.Equal(t, "/adrive/v1.0/openFile/create", req.URL.Path)
		require.JSONEq(t, `{"name":"report.md","drive_id":"d","parent_file_id":"folder","type":"file","size":3,"check_name_mode":"refuse","part_info_list":[{"part_number":1}]}`, string(b))
		if tr.stop == "exists" {
			body = `{"exist":true,"file_id":"old","upload_id":"old","part_info_list":[{"part_number":1,"upload_url":"https://upload.invalid/x"}]}`
		} else {
			body = `{"file_id":"new","upload_id":"up","part_info_list":[{"part_number":1,"upload_url":"https://upload.invalid/x"}]}`
		}
	case 2:
		require.Equal(t, "PUT", req.Method)
		require.Equal(t, "abc", string(b))
		require.Empty(t, req.Header.Get("Authorization"))
		if tr.stop == "part" {
			code = 409
		}
	case 3:
		require.Equal(t, "/adrive/v1.0/openFile/complete", req.URL.Path)
		require.JSONEq(t, `{"file_id":"new","drive_id":"d","upload_id":"up"}`, string(b))
		body = `{"file_id":"new","file_name":"report.md","size":3}`
		if tr.stop == "complete" {
			body = `{"exist":true,"file_id":"new","name":"report.md","size":3}`
		}
	default:
		t.Fatal("unexpected retry")
	}
	return &http.Response{Request: req, StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestAliyunExclusive(t *testing.T) {
	old, client := base.NoRedirectClient, base.HttpClient
	t.Cleanup(func() { base.NoRedirectClient, base.HttpClient = old, client })
	d := &AliyundriveOpen{DriveId: "d", limiter: getLimiterForUser("test-exclusive")}
	defer d.limiter.free()
	d.AccessToken = "demo"
	for stop, count := range map[string]int{"exists": 1, "part": 2, "complete": 3, "success": 3} {
		tr := &createTransport{t: t, stop: stop}
		base.NoRedirectClient = resty.New().SetTransport(tr)
		base.HttpClient = &http.Client{Transport: tr}
		err := d.CreateExclusive(t.Context(), &model.Object{ID: "folder", IsFolder: true}, "report.md", []byte("abc"))
		if stop == "success" {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, os.ErrExist)
		}
		require.Equal(t, count, tr.step)
	}
}
