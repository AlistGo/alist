package s3

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/stretchr/testify/require"
)

func TestCreateExclusiveConditionalPut(t *testing.T) {
	d := &S3{Addition: Addition{Endpoint: "https://s3.us-east-1.amazonaws.com", Region: "us-east-1", Bucket: "test-bucket", AccessKeyID: "fixture", SecretAccessKey: "fixture"}}
	require.NoError(t, d.initSession())
	d.client = d.getClient(false)
	d.client.Handlers.Send.Clear()
	sends := 0
	d.client.Handlers.Send.PushBack(func(r *request.Request) {
		sends++
		require.Equal(t, "PUT", r.HTTPRequest.Method)
		require.Equal(t, "*", r.HTTPRequest.Header.Get("If-None-Match"))
		require.Contains(t, r.HTTPRequest.Header.Get("Authorization"), "if-none-match")
		require.Equal(t, "/out/test.md", r.HTTPRequest.URL.Path)
		r.HTTPResponse = &http.Response{StatusCode: 412, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("<Error><Code>PreconditionFailed</Code></Error>"))}
	})
	dir := &model.Object{Path: "/out", IsFolder: true}
	require.Error(t, d.CreateExclusive(t.Context(), dir, "test.md", []byte("data")))
	require.Equal(t, 1, sends)
	d.Endpoint = "https://s3.example.com"
	require.False(t, d.CanCreateExclusive())
	require.Error(t, d.CreateExclusive(t.Context(), dir, "test.md", nil))
	require.Equal(t, 1, sends)
}
