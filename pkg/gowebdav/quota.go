package gowebdav

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Quota requests RFC 4331 properties only on the configured folder. Use the
// same authentication, cookies and path escaping as other WebDAV operations.
func (c *Client) Quota(ctx context.Context, path string) (used, available int64, err error) {
	const body = `<D:propfind xmlns:D="DAV:"><D:prop><D:quota-used-bytes/><D:quota-available-bytes/></D:prop></D:propfind>`
	res, err := c.req("PROPFIND", strings.TrimRight(path, "/")+"/", strings.NewReader(body), func(r *http.Request) {
		*r = *r.WithContext(ctx)
		r.Header.Set("Depth", "0")
		r.Header.Set("Content-Type", "application/xml; charset=utf-8")
	})
	if err != nil {
		return 0, 0, err
	}
	defer res.Body.Close()
	missing := errors.New("WebDAV quota unavailable")
	if res.StatusCode != http.StatusMultiStatus {
		return 0, 0, missing
	}
	var result struct {
		XMLName   xml.Name `xml:"DAV: multistatus"`
		Responses []struct {
			Stats []struct {
				Status string `xml:"DAV: status"`
				Prop   struct {
					Used      *string `xml:"DAV: quota-used-bytes"`
					Available *string `xml:"DAV: quota-available-bytes"`
				} `xml:"DAV: prop"`
			} `xml:"DAV: propstat"`
		} `xml:"DAV: response"`
	}
	if err = xml.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&result); err != nil || len(result.Responses) != 1 {
		return 0, 0, missing
	}
	var u, a *string
	for _, s := range result.Responses[0].Stats {
		fields := strings.Fields(s.Status)
		if len(fields) < 2 || fields[1] != "200" {
			continue
		}
		if s.Prop.Used != nil {
			u = s.Prop.Used
		}
		if s.Prop.Available != nil {
			a = s.Prop.Available
		}
	}
	if u == nil || a == nil {
		return 0, 0, missing
	}
	used, e1 := strconv.ParseInt(strings.TrimSpace(*u), 10, 64)
	available, e2 := strconv.ParseInt(strings.TrimSpace(*a), 10, 64)
	if e1 != nil || e2 != nil || used < 0 || available < 0 {
		return 0, 0, missing
	}
	return used, available, nil
}
