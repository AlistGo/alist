// Credits: https://pkg.go.dev/github.com/rclone/rclone@v1.65.2/cmd/serve/s3
// Package s3 implements a fake s3 server for alist
package s3

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"net/http"

	"github.com/alist-org/gofakes3"
)

// Make a new S3 Server to serve the remote.
// Both the access key id and the secret access key must be configured;
// otherwise gofakes3 would skip request authentication entirely.
func NewServer(ctx context.Context) (h http.Handler, err error) {
	authList := authlistResolver()
	if len(authList) == 0 {
		return nil, errors.New("s3 access key id and secret access key must both be configured when s3 is enabled")
	}
	return newServer(ctx, authList), nil
}

// newTestServer builds a server without V4 auth enforcement for tests that
// exercise backend behaviour (list/multipart) rather than authentication.
func newTestServer(ctx context.Context) http.Handler {
	return newServer(ctx, nil)
}

func newServer(ctx context.Context, authList map[string]string) http.Handler {
	var newLogger logger
	opts := []gofakes3.Option{
		gofakes3.WithLogger(newLogger),
		gofakes3.WithRequestID(rand.Uint64()),
		gofakes3.WithoutVersioning(),
		gofakes3.WithIntegrityCheck(true), // Check Content-MD5 if supplied
	}
	if len(authList) > 0 {
		opts = append(opts, gofakes3.WithV4Auth(authList))
	}
	faker := gofakes3.New(newBackend(), opts...)
	return multipartInitXML(faker.Server())
}

// gofakes3 v0.0.7 uses the Go type name as the XML root for this response.
func multipartInitXML(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !r.URL.Query().Has("uploads") {
			next.ServeHTTP(w, r)
			return
		}
		resp := &multipartInitResponse{ResponseWriter: w}
		next.ServeHTTP(resp, r)
		body := resp.body.Bytes()
		if resp.status == http.StatusOK && bytes.Contains(body, []byte("<InitiateMultipartUpload>")) {
			body = bytes.Replace(body, []byte("<InitiateMultipartUpload>"), []byte("<InitiateMultipartUploadResult>"), 1)
			body = bytes.Replace(body, []byte("</InitiateMultipartUpload>"), []byte("</InitiateMultipartUploadResult>"), 1)
			w.Header().Del("Content-Length")
		}
		if resp.status != 0 {
			w.WriteHeader(resp.status)
		}
		if len(body) != 0 {
			_, _ = w.Write(body)
		}
	})
}

type multipartInitResponse struct {
	http.ResponseWriter
	body   bytes.Buffer
	status int
}

func (w *multipartInitResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *multipartInitResponse) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(p)
}
