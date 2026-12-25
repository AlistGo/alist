package lanzou

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/go-resty/resty/v2"
)

func TestFindFileID(t *testing.T) {
	tests := []struct {
		name string
		html string
		want string
		ok   bool
	}{
		{name: "legacy single quoted path", html: `url: '/ajaxm.php?file=12345'`, want: "12345", ok: true},
		{name: "double quoted path", html: `url: "/ajaxm.php?file=23456"`, want: "23456", ok: true},
		{name: "absolute URL", html: `url: "https://example.lanzouv.com/ajaxm.php?file=34567"`, want: "34567", ok: true},
		{name: "unquoted expression", html: `fetch('/ajaxm.php?file=45678&p=1')`, want: "45678", ok: true},
		{name: "password file endpoint", html: `url : '/ajaxfile.php?file=215138709'`, want: "215138709", ok: true},
		{name: "ajaxfiles endpoint", html: `url: '/ajaxfiles.php?file=12345'`, want: "12345", ok: true},
		{name: "f_id variable", html: `var f_id = '56789';`, want: "56789", ok: true},
		{name: "fid variable without quotes", html: `let fid=67890;`, want: "67890", ok: true},
		{name: "missing ID", html: `url: '/ajaxm.php?action=downprocess'`, ok: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := findFileID(tt.html)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("findFileID() = (%q, %v), want (%q, %v)", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestGetAjaxURL(t *testing.T) {
	tests := []struct {
		name string
		html string
		want string
	}{
		{name: "legacy page with file ID", html: `url: '/ajaxm.php?file=12345'`, want: "https://pan.lanzoui.com/ajaxm.php?file=12345"},
		{name: "relative password file endpoint", html: `url : '/ajaxfile.php?file=215138709'`, want: "https://pan.lanzoui.com/ajaxfile.php?file=215138709"},
		{name: "absolute password file endpoint", html: `url : 'https://apifile.woozooo.com/ajaxfile.php?file=215138709'`, want: "https://apifile.woozooo.com/ajaxfile.php?file=215138709"},
		{name: "relative ajaxfiles endpoint", html: `url: '/ajaxfiles.php?file=12345'`, want: "https://pan.lanzoui.com/ajaxfiles.php?file=12345"},
		{name: "absolute ajaxfiles endpoint", html: `url: "https://download.example/ajaxfiles.php?file=12345"`, want: "https://download.example/ajaxfiles.php?file=12345"},
		{name: "extra query parameters", html: `url: "/ajaxfiles.php?v=2&file=12345&token=a%2Bb"`, want: "https://pan.lanzoui.com/ajaxfiles.php?v=2&file=12345&token=a%2Bb"},
		{name: "new page without file ID", html: `data: {'action':'downprocess','sign':sign,'ves':1}`, want: "https://pan.lanzoui.com/ajaxm.php"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getAjaxURL(tt.html, "https://pan.lanzoui.com"); got != tt.want {
				t.Fatalf("getAjaxURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGetFilesByShareURLWithoutFileID(t *testing.T) {
	originalClient, originalNoRedirectClient := base.RestyClient, base.NoRedirectClient
	base.RestyClient = resty.New()
	base.NoRedirectClient = resty.New().SetRedirectPolicy(resty.RedirectPolicyFunc(
		func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	))
	t.Cleanup(func() {
		base.RestyClient = originalClient
		base.NoRedirectClient = originalNoRedirectClient
	})

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fn":
			fmt.Fprint(w, `<script>var sign = 'test-sign'; data: {'action':'downprocess','sign':sign,'ves':1}</script>`)
		case "/ajaxm.php":
			if r.URL.RawQuery != "" {
				t.Errorf("unexpected ajaxm query: %q", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"zt":1,"dom":%q,"url":"download","inf":0}`, server.URL)
		case "/file/download":
			w.Header().Set("Location", server.URL+"/direct")
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	d := &LanZou{Addition: Addition{ShareUrl: server.URL, UserAgent: "test"}}
	sharePage := `<title>test.txt - 蓝奏云</title><iframe src="/fn"></iframe><span>大小 1 M</span>`
	file, err := d.getFilesByShareUrl("share-id", "", sharePage)
	if err != nil {
		t.Fatalf("getFilesByShareUrl() error = %v", err)
	}
	if file.Url != server.URL+"/direct" {
		t.Fatalf("file URL = %q, want %q", file.Url, server.URL+"/direct")
	}
}

func TestGetPasswordFileThroughAjaxfileEndpoint(t *testing.T) {
	t.Run("relative ajaxfile", func(t *testing.T) {
		testPasswordFile(t, "/ajaxfile.php?file=215138709", false, http.StatusFound)
	})
	t.Run("absolute ajaxfile", func(t *testing.T) {
		testPasswordFile(t, "/ajaxfile.php?file=215138709", true, http.StatusFound)
	})
	t.Run("absolute ajaxfiles", func(t *testing.T) {
		testPasswordFile(t, "/ajaxfiles.php?file=215138709&token=a%2Bb", true, http.StatusFound)
	})
	t.Run("download error", func(t *testing.T) {
		testPasswordFile(t, "/ajaxfile.php?file=215138709", false, http.StatusBadRequest)
	})
}

func testPasswordFile(t *testing.T, endpoint string, absolute bool, downloadStatus int) {
	t.Helper()
	originalClient, originalNoRedirectClient := base.RestyClient, base.NoRedirectClient
	base.RestyClient = resty.New()
	base.NoRedirectClient = resty.New().SetRedirectPolicy(resty.RedirectPolicyFunc(
		func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	))
	t.Cleanup(func() {
		base.RestyClient = originalClient
		base.NoRedirectClient = originalNoRedirectClient
	})

	var server, api *httptest.Server
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/share-id":
			ajaxURL := endpoint
			if absolute {
				ajaxURL = api.URL + endpoint
			}
			http.SetCookie(w, &http.Cookie{Name: "share_session", Value: "ok", Path: "/"})
			fmt.Fprintf(w, `<title>protected.apk - 蓝奏云</title><div id="passwddiv"></div><script>
function down_p(){
var sign = 'test-sign';
// url: '/ajaxm.php?file=1'
$.ajax({
  url:'%s',
  data:{'action':'downprocess','sign':sign,'kd':1,'p':pwd}
});
}</script><span>大小 1 M</span>`, ajaxURL)
		case endpoint:
			if r.Method != http.MethodPost || "http://"+r.Host != api.URL {
				t.Errorf("unexpected AJAX request: %s %s%s", r.Method, r.Host, r.RequestURI)
			}
			cookie, err := r.Cookie("share_session")
			if err != nil || cookie.Value != "ok" {
				t.Errorf("share cookie missing: %v", err)
			}
			if got := r.Header.Get("Referer"); got != server.URL+"/share-id" {
				t.Errorf("Referer = %q", got)
			}
			if got := r.Header.Get("Origin"); got != server.URL {
				t.Errorf("Origin = %q", got)
			}
			if got := r.Header.Get("X-Requested-With"); got != "XMLHttpRequest" {
				t.Errorf("X-Requested-With = %q", got)
			}
			if got := r.PostFormValue("sign"); got != "test-sign" {
				t.Errorf("sign = %q", got)
			}
			if got := r.PostFormValue("p"); got != "1234" {
				t.Errorf("password = %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"zt":1,"dom":%q,"url":"download","inf":"protected.apk"}`, server.URL)
		case "/file/download":
			if downloadStatus == http.StatusBadRequest {
				http.Error(w, "Time Out", downloadStatus)
				return
			}
			w.Header().Set("Location", server.URL+"/direct")
			w.WriteHeader(http.StatusFound)
		default:
			t.Errorf("unexpected request: %s", r.RequestURI)
			http.NotFound(w, r)
		}
	})
	server = httptest.NewServer(handler)
	t.Cleanup(server.Close)
	api = server
	if absolute {
		api = httptest.NewServer(handler)
		t.Cleanup(api.Close)
	}

	d := &LanZou{Addition: Addition{ShareUrl: server.URL, UserAgent: "test"}}
	file, err := d.GetFilesByShareUrl("share-id", "1234")
	if downloadStatus == http.StatusBadRequest {
		if err == nil || !strings.Contains(err.Error(), "400") {
			t.Fatalf("expected HTTP 400, got %v", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("GetFilesByShareUrl() error = %v", err)
	}
	if file.Url != server.URL+"/direct" {
		t.Fatalf("file URL = %q, want %q", file.Url, server.URL+"/direct")
	}
}
