package _189_tv_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/model"
)

func TestRepeatedSessionRejectionPreservesCredentials(t *testing.T) {
	for name, body := range map[string]string{
		"errorCode": `{"errorCode":"InvalidSessionKey","errorMsg":"expired"}`,
		"res_code":  `{"res_code":"InvalidSessionKey","res_message":"expired"}`,
		"xml":       `<error><code>InvalidSessionKey</code><message>expired</message></error>`,
	} {
		t.Run(name, func(t *testing.T) {
			s := setup(t)
			id, d, err := create(t, `{"access_token":"tv-token"}`)
			if err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			s.listError = body
			s.mu.Unlock()
			if _, err := d.List(context.Background(), &model.Object{ID: "-11"}, model.ListArgs{}); err == nil {
				t.Fatal("a rejected replacement session succeeded")
			}
			s.mu.Lock()
			merges := s.merges
			s.mu.Unlock()
			if merges != 2 {
				t.Fatalf("session exchanged %d times, want one initial and one replacement", merges)
			}
			if savedAddition(t, id)["access_token"] != "tv-token" {
				t.Fatal("session rejection discarded the saved login credential")
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLoginFailuresDoNotExposeAccessToken(t *testing.T) {
	for _, mode := range []string{"transport", "provider"} {
		t.Run(mode, func(t *testing.T) {
			setup(t)
			base.RestyClient.SetTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if mode == "transport" {
					return nil, context.Canceled
				}
				return &http.Response{
					StatusCode: http.StatusBadRequest, Header: make(http.Header), Request: r,
					Body: io.NopCloser(strings.NewReader(`{"res_code":"InvalidAccessToken","res_message":"invalid e189AccessToken=tv-token"}`)),
				}, nil
			}))
			_, d, err := create(t, `{"access_token":"tv-token"}`)
			if err == nil {
				t.Fatal("failed login succeeded")
			}
			if strings.Contains(err.Error(), "tv-token") || strings.Contains(d.GetStorage().Status, "tv-token") {
				t.Fatal("login failure exposed the access token")
			}
			if mode == "transport" && !errors.Is(err, context.Canceled) {
				t.Fatal("redacted transport failure lost its cancellation cause")
			}
			if mode == "provider" && !strings.Contains(err.Error(), "sign in again on the storage page") {
				t.Fatalf("a rejected access token does not say how to sign in again: %v", err)
			}
		})
	}
}

func TestMalformedResponsesAreNotEmptyDirectories(t *testing.T) {
	for _, body := range []string{"not JSON", "null", "[]", `{}`, `{"res_code":0} trailing`} {
		t.Run(body, func(t *testing.T) {
			s := setup(t)
			_, d, err := create(t, `{"access_token":"tv-token"}`)
			if err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			s.listError = body
			s.mu.Unlock()
			if _, err := d.List(context.Background(), &model.Object{ID: "-11"}, model.ListArgs{}); err == nil {
				t.Fatal("malformed provider response reported an empty directory")
			}
		})
	}
}
