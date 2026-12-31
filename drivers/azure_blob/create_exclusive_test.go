package azure_blob

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/stretchr/testify/require"
)

func TestConditionalCreate(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.Header.Get("If-None-Match") != "*" || r.URL.Path != "/container/folder/test.md" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != "data" {
			t.Error("bad payload")
		}
		if requests.Add(1) == 1 {
			w.WriteHeader(201)
		} else {
			w.WriteHeader(412)
		}
	}))
	defer s.Close()
	c, err := container.NewClientWithNoCredential(s.URL+"/container", nil)
	require.NoError(t, err)
	d := AzureBlob{containerClient: c}
	dir := &model.Object{Path: "folder/", IsFolder: true}
	require.NoError(t, d.CreateExclusive(t.Context(), dir, "test.md", []byte("data")))
	require.Error(t, d.CreateExclusive(t.Context(), dir, "test.md", []byte("data")))
	require.Error(t, d.CreateExclusive(t.Context(), dir, "../test.md", nil))
	require.Equal(t, int32(2), requests.Load())
}
