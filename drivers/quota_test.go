package drivers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/drivers/pikpak"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/go-resty/resty/v2"
)

type quotaTransport func(*http.Request) (*http.Response, error)

func (f quotaTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func quotaDriver(t *testing.T, name, config string) driver.Driver {
	t.Helper()
	newDriver, err := op.GetDriver(name)
	if err != nil {
		t.Fatal(name, err)
	}
	d := newDriver()
	if config != "" {
		if err := json.Unmarshal([]byte(config), d.GetAddition()); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func TestQuotaProviderRegistry(t *testing.T) {
	names := []string{
		"115 Cloud", "115 Open", "123Pan", "123 Open", "139Yun",
		"189Cloud", "189CloudPC", "189CloudTV", "AList V3", "Aliyundrive",
		"AliyundriveOpen", "BaiduNetdisk", "Cloudreve", "Cloudreve V4", "CSTCloudCapsule",
		"Doubao", "DoubaoNew", "Dropbox", "Gofile", "GoogleDrive",
		"GuangYaPan", "ILanZou", "FeijiPan", "Local", "MediaFire",
		"Mega_nz", "Misskey", "MoPan", "Onedrive", "OnedriveAPP",
		"pCloud", "PikPak", "ProtonDrive", "Quark", "UC",
		"Seafile", "SFTP", "SMB", "Terabox", "Thunder",
		"ThunderExpert", "ThunderBrowser", "ThunderBrowserExpert", "ThunderX", "ThunderXExpert",
		"WebDav", "WeiYun", "WoPan", "YandexDisk",
	}
	for _, name := range names {
		if _, ok := quotaDriver(t, name, "").(driver.Quota); !ok {
			t.Errorf("%s missing quota", name)
		}
	}
	for _, name := range []string{"Alias", "Chunker", "Crypt"} {
		if _, ok := quotaDriver(t, name, "").(driver.QuotaSource); !ok {
			t.Errorf("%s missing source", name)
		}
	}
}

func TestQuotaProviderResponses(t *testing.T) {
	original := base.RestyClient
	t.Cleanup(func() { base.RestyClient = original })
	const address = `{"address":"https://storage.invalid"}`
	const doubao = `{"code":0,"data":{"total_size_limit_bytes":"100","used_size_bytes":"25"}}`
	const lan = `{"code":200,"map":{"totalSize":60,"vipSize":30,"rewardSize":10,"usedSize":25}}`
	const graph = `{"quota":{"total":100,"used":25}}`
	for _, tc := range []struct {
		name, config, method, path, body string
		unit                             int64
	}{
		{"123Pan", "", "GET", "/b/api/user/info", `{"code":0,"data":{"SpacePermanent":60,"SpaceTemp":40,"SpaceUsed":25}}`, 1},
		{"139Yun", `{"type":"personal_new","user_domain_id":"id"}`, "POST", "/user/disk/quota/detail", `{"success":true,"data":{"diskSize":"100","freeDiskSize":75}}`, 1 << 20},
		{"GoogleDrive", "", "GET", "/drive/v3/about", `{"storageQuota":{"limit":"100","usage":"25"}}`, 1},
		{"GoogleDrive", `{"root_folder_id":"shared"}`, "GET", "/drive/v3/files/shared", `{"id":"shared","driveId":"other"}`, 0},
		{"GoogleDrive", "", "GET", "/drive/v3/about", `{"storageQuota":{"usage":"25"}}`, 0},
		{"Onedrive", `{"region":"global"}`, "GET", "/v1.0/me/drive", graph, 1},
		{"Onedrive", `{"region":"cn","is_sharepoint":true,"site_id":"abc"}`, "GET", "/v1.0/sites/abc/drive", graph, 1},
		{"OnedriveAPP", `{"region":"global","email":"user@example.org"}`, "GET", "/v1.0/users/user@example.org/drive", graph, 1},
		{"Cloudreve", address, "GET", "/api/v3/user/storage", `{"code":0,"data":{"total":100,"used":25}}`, 1},
		{"Cloudreve V4", address, "GET", "/api/v4/user/capacity", `{"code":0,"data":{"total":100,"used":25}}`, 1},
		{"Seafile", address, "GET", "/api2/account/info/", `{"total":100,"usage":25}`, 1},
		{"Misskey", `{"endpoint":"https://storage.invalid"}`, "POST", "/api/drive", `{"capacity":100,"usage":25}`, 1},
		{"Dropbox", "", "POST", "/2/users/get_space_usage", `{"allocation":{".tag":"individual","allocated":100},"used":25}`, 1},
		{"Dropbox", "", "POST", "/2/users/get_space_usage", `{"allocation":{".tag":"team","allocated":100,"used":25},"used":2}`, 1},
		{"Dropbox", "", "POST", "/2/users/get_space_usage", `{"allocation":{".tag":"team","allocated":100},"used":2}`, 0},
		{"YandexDisk", "", "GET", "/v1/disk", `{"total_space":100,"used_space":25}`, 1},
		{"ILanZou", "", "GET", "/proved/user/account/map", lan, 1024},
		{"FeijiPan", "", "GET", "/app/user/account/map", lan, 1024},
		{"Doubao", "", "POST", "/alice/aispace/facade/get_user_storage", doubao, 1},
		{"DoubaoNew", "", "POST", "/alice/aispace/facade/get_user_storage", doubao, 1},
		{"PikPak", "", "GET", "/drive/v1/about", `{"quota":{"limit":"100","usage":"25"}}`, 1},
		{"MediaFire", "", "POST", "/api/1.5/user/get_info.php", `{"response":{"result":"Success","user_info":{"storage_limit":"100","used_storage_size":"25"}}}`, 1},
		{"pCloud", `{"hostname":"us"}`, "POST", "/userinfo", `{"result":0,"quota":100,"usedquota":25}`, 1},
		{"AList V3", `{"url":"https://storage.invalid","token":"test","root_folder_path":"/cloud"}`, "PROPFIND", "/dav/cloud/", `<multistatus xmlns="DAV:"><response><propstat><prop><quota-used-bytes>25</quota-used-bytes><quota-available-bytes>75</quota-available-bytes></prop><status>HTTP/1.1 200 OK</status></propstat></response></multistatus>`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := quotaDriver(t, tc.name, tc.config)
			if p, ok := d.(*pikpak.PikPak); ok {
				p.Common = &pikpak.Common{}
			}
			count := 0
			base.RestyClient = resty.New().SetTransport(quotaTransport(func(r *http.Request) (*http.Response, error) {
				count++
				if r.Method != tc.method || r.URL.Path != tc.path {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				if tc.path == "/drive/v3/about" && r.URL.RawQuery != "fields=storageQuota" {
					t.Error("wrong Drive fields")
				}
				code, content := 200, "application/json"
				if r.Method == "PROPFIND" {
					code, content = 207, "application/xml"
					if r.Header.Get("Authorization") != "Bearer test" {
						t.Error("missing authorization")
					}
				}
				return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{content}}, Body: io.NopCloser(strings.NewReader(tc.body)), Request: r}, nil
			}))
			q, err := d.(driver.Quota).GetQuota(context.Background())
			if count != 1 || (err == nil) != (tc.unit != 0) || q.Total != 100*tc.unit || q.Used != 25*tc.unit {
				t.Errorf("requests %d quota %+v err %v", count, q, err)
			}
		})
	}
}

func TestQuotaLocalFilesystem(t *testing.T) {
	cfg, _ := json.Marshal(map[string]string{"root_folder_path": t.TempDir()})
	d := quotaDriver(t, "Local", string(cfg))
	q, err := d.(driver.Quota).GetQuota(context.Background())
	if err != nil || q.Total <= 0 || q.Used < 0 || q.Available() > q.Total {
		t.Fatal(q, err)
	}
}
