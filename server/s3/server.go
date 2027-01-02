// Credits: https://pkg.go.dev/github.com/rclone/rclone@v1.65.2/cmd/serve/s3
// Package s3 implements a fake s3 server for alist
package s3

import (
	"bytes"
	"context"
	"encoding/xml"
	"math/rand"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/alist-org/gofakes3"
)

// Make a new S3 Server to serve the remote
func NewServer(ctx context.Context) (h http.Handler, err error) {
	var newLogger logger
	faker := gofakes3.New(
		newBackend(),
		// gofakes3.WithHostBucket(!opt.pathBucketMode),
		gofakes3.WithLogger(newLogger),
		gofakes3.WithRequestID(rand.Uint64()),
		gofakes3.WithoutVersioning(),
		gofakes3.WithV4Auth(authlistResolver()),
		gofakes3.WithIntegrityCheck(true), // Check Content-MD5 if supplied
	)

	return multipartInitXML(dropExtraDirMarker(faker.Server())), nil
}

// gofakes3 v0.0.7 appends the directory placeholder to every listing page that
// lacks it, ignoring max-keys and the marker. The backend pages the placeholder
// itself, with a LastModified, so the copy without one is removed here.
func dropExtraDirMarker(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefix := r.URL.Query().Get("prefix")
		_, object, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if r.Method != http.MethodGet || object != "" || !strings.HasSuffix(prefix, "/") {
			next.ServeHTTP(w, r)
			return
		}
		resp := &bufferedResponse{ResponseWriter: w}
		next.ServeHTTP(resp, r)
		resp.flush(removeUndatedKey(resp.body.Bytes(), prefix))
	})
}

// removeUndatedKey cuts the Contents element for key that has no LastModified
// and lowers KeyCount to match. Any other body is returned unchanged.
func removeUndatedKey(body []byte, key string) []byte {
	dec := xml.NewDecoder(bytes.NewReader(body))
	for {
		start := dec.InputOffset()
		token, err := dec.Token()
		if err != nil {
			return body
		}
		element, ok := token.(xml.StartElement)
		if !ok || element.Name.Local != "Contents" {
			continue
		}
		var content struct {
			Key          string
			LastModified string
		}
		if err := dec.DecodeElement(&content, &element); err != nil {
			return body
		}
		if content.Key != key || content.LastModified != "" {
			continue
		}
		out := append(body[:start:start], body[dec.InputOffset():]...)
		return keyCountXML.ReplaceAllFunc(out, func(match []byte) []byte {
			n, err := strconv.Atoi(string(keyCountXML.FindSubmatch(match)[1]))
			if err != nil {
				return match
			}
			return []byte("<KeyCount>" + strconv.Itoa(n-1) + "</KeyCount>")
		})
	}
}

var keyCountXML = regexp.MustCompile(`<KeyCount>(\d+)</KeyCount>`)

// gofakes3 v0.0.7 uses the Go type name as the XML root for this response.
func multipartInitXML(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !r.URL.Query().Has("uploads") {
			next.ServeHTTP(w, r)
			return
		}
		resp := &bufferedResponse{ResponseWriter: w}
		next.ServeHTTP(resp, r)
		body := resp.body.Bytes()
		if resp.status == http.StatusOK && bytes.Contains(body, []byte("<InitiateMultipartUpload>")) {
			body = bytes.Replace(body, []byte("<InitiateMultipartUpload>"), []byte("<InitiateMultipartUploadResult>"), 1)
			body = bytes.Replace(body, []byte("</InitiateMultipartUpload>"), []byte("</InitiateMultipartUploadResult>"), 1)
		}
		resp.flush(body)
	})
}

// bufferedResponse holds a response back so that its body can be rewritten.
type bufferedResponse struct {
	http.ResponseWriter
	body   bytes.Buffer
	status int
}

// flush sends the held status with body, which may differ from what was written.
func (w *bufferedResponse) flush(body []byte) {
	w.Header().Del("Content-Length")
	if w.status != 0 {
		w.ResponseWriter.WriteHeader(w.status)
	}
	if len(body) != 0 {
		_, _ = w.ResponseWriter.Write(body)
	}
}

func (w *bufferedResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *bufferedResponse) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(p)
}
