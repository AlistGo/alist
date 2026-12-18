package icloud_drive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/op"
	"github.com/google/uuid"
)

var errNeed2FA = errors.New("two-factor authentication required")

// saveStorage persists refreshed credentials; replaced in tests.
var saveStorage = op.MustSaveDriverStorage

// ---------- authentication ----------

// passwordLogin signs in with Apple ID + password (+ saved trust token).
// Returns errNeed2FA when Apple asks for a verification code.
func (d *ICloudDrive) passwordLogin(ctx context.Context) error {
	s := d.sess
	s.TrustToken = d.TrustToken
	for range 2 {
		if err := s.signIn(ctx, d.AppleID, d.Password); err != nil {
			return err
		}
		if s.requires2FA() {
			return errNeed2FA
		}
		err := s.authWithToken(ctx)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errDomainChanged) {
			return err
		}
		// account lives on iCloud.com.cn: start over on that domain
		s.clearCookies()
		s.AccountInfo = accountInfo{}
	}
	return errors.New("iCloud account domain changed repeatedly")
}

// start2FA triggers a code (push to trusted devices, or SMS when the account has no
// trusted device), stores the pending session in AuthState and returns the message
// shown as storage status.
func (d *ICloudDrive) start2FA(ctx context.Context, smsIndex int) error {
	s := d.sess
	st, err := s.getAuthState(ctx)
	if smsIndex == 0 && err == nil && st.NoTrustedDevices && len(st.TrustedPhoneNumbers) > 0 {
		smsIndex = 1
	}
	if smsIndex > 0 {
		if err != nil {
			return fmt.Errorf("failed to get trusted phone numbers: %w", err)
		}
		if len(st.TrustedPhoneNumbers) == 0 {
			return errors.New("no trusted phone numbers on this account")
		}
		if smsIndex > len(st.TrustedPhoneNumbers) {
			smsIndex = 1
		}
		p := st.TrustedPhoneNumbers[smsIndex-1]
		mode := p.PushMode
		if mode == "" {
			mode = "sms"
		}
		if err := s.requestSMS(ctx, p.ID, mode); err != nil {
			return fmt.Errorf("failed to send SMS code: %w", err)
		}
		d.AuthState = s.savePending(p.ID, mode)
		var phones []string
		for i, ph := range st.TrustedPhoneNumbers {
			phones = append(phones, fmt.Sprintf("sms:%d=%s", i+1, ph.NumberWithDialCode))
		}
		return fmt.Errorf("2FA: a code was sent by SMS to %s. Enter it in \"two_fa_code\" and save again (phones: %s)",
			p.NumberWithDialCode, strings.Join(phones, ", "))
	}
	if err := s.requestPush(ctx); err != nil {
		// pre iOS 26.4 devices get the push from sign-in anyway
		d.AuthState = s.savePending(0, "")
		return fmt.Errorf("2FA: could not request a push (%v). If no code appeared on your Apple device, enter \"sms\" in \"two_fa_code\" and save again", err)
	}
	d.AuthState = s.savePending(0, "")
	return errors.New("2FA: a verification code was pushed to your trusted Apple devices. " +
		"Enter the 6-digit code in \"two_fa_code\" and save again (or enter \"sms\" to get it by text message)")
}

// finish2FA validates the code entered by the user against the pending session.
func (d *ICloudDrive) finish2FA(ctx context.Context, code string) error {
	p, err := loadPending(d.AuthState)
	if err != nil {
		d.AuthState = ""
		return err
	}
	s := d.sess
	if err := s.restorePending(p); err != nil {
		return err
	}
	s.TrustToken = d.TrustToken

	lower := strings.ToLower(code)
	if strings.HasPrefix(lower, "sms") {
		idx := 1
		if n, err := strconv.Atoi(strings.TrimLeft(lower[3:], ": ")); err == nil && n > 0 {
			idx = n
		}
		return d.start2FA(ctx, idx)
	}
	code = strings.ReplaceAll(code, " ", "")
	if p.PhoneID != 0 {
		err = s.validateSMS(ctx, code, p.PhoneID, p.PhoneMode)
	} else {
		err = s.validate2FACode(ctx, code)
	}
	d.AuthState = ""
	if errors.Is(err, errDomainChanged) {
		// we hold a fresh trust token now, so signing in on the new domain skips 2FA
		d.TrustToken = s.TrustToken
		s.clearCookies()
		err = d.passwordLogin(ctx)
		if errors.Is(err, errNeed2FA) {
			return d.start2FA(ctx, 0)
		}
	}
	if err != nil {
		return fmt.Errorf("%w. Save again to get a new code", err)
	}
	return nil
}

// afterLogin finishes setup once the session has valid iCloud cookies.
func (d *ICloudDrive) afterLogin(ctx context.Context) error {
	s := d.sess
	// persist what we have even if ADP approval is still pending
	d.TrustToken = s.TrustToken
	if s.DomainToUse != "" {
		d.Region = regionChina
	}
	pcsErr := s.ensurePCS(ctx, d.pcsWait())
	d.Cookies = s.cookieString()
	if pcsErr != nil {
		return pcsErr
	}
	drive, docs := s.AccountInfo.Webservices[wsDrive], s.AccountInfo.Webservices[wsDocs]
	if drive == nil || drive.URL == "" || docs == nil || docs.URL == "" {
		return errors.New("iCloud Drive is not available for this account (is iCloud Drive enabled?)")
	}
	d.driveURL = strings.TrimRight(drive.URL, "/")
	d.docsURL = strings.TrimRight(docs.URL, "/")
	return nil
}

func (d *ICloudDrive) pcsWait() time.Duration {
	if d.PCSTimeout <= 0 {
		return 0
	}
	return time.Duration(d.PCSTimeout) * time.Second
}

// reauth renews the iCloud cookies with the saved trust token at runtime.
func (d *ICloudDrive) reauth(ctx context.Context) error {
	d.authMu.Lock()
	defer d.authMu.Unlock()
	if err := d.sess.validateSession(ctx); err != nil {
		d.sess.clearCookies()
		if err := d.passwordLogin(ctx); err != nil {
			if errors.Is(err, errNeed2FA) {
				return errors.New("iCloud trust token expired: edit this storage and save it to redo two-factor authentication")
			}
			return err
		}
	}
	err := d.afterLogin(ctx)
	saveStorage(d)
	return err
}

// ---------- API calls ----------

// api performs a JSON call; build is invoked per attempt so headers pick up refreshed cookies.
func (d *ICloudDrive) api(ctx context.Context, build func() reqOpts, out any, idempotent bool) error {
	reauthed := false
	for attempt := 0; ; attempt++ {
		_, err := d.sess.doJSON(ctx, build(), out)
		if err == nil {
			return nil
		}
		st := statusOf(err)
		if (st == 401 || st == 421 || st == 423) && !reauthed {
			reauthed = true
			if st == 423 { // stale/missing ADP cookie
				d.sess.mu.Lock()
				d.sess.mergeCookies([]*http.Cookie{{Name: "X-APPLE-WEBAUTH-PCS-Documents"}})
				d.sess.mu.Unlock()
			}
			if rerr := d.reauth(ctx); rerr != nil {
				return rerr
			}
			continue
		}
		if idempotent && attempt < 3 && (st == 400 || st == 409 || st == 429 || st >= 500) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second << attempt):
			}
			continue
		}
		return err
	}
}

func (d *ICloudDrive) listFolder(ctx context.Context, id string) ([]*driveItem, error) {
	var out []*driveItem
	err := d.api(ctx, func() reqOpts {
		return reqOpts{
			Method:  http.MethodPost,
			URL:     d.driveURL + "/retrieveItemDetailsInFolders",
			Headers: d.sess.headers(),
			JSON:    []map[string]any{{"drivewsid": id, "partialData": false, "includeHierarchy": false}},
		}
	}, &out, true)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("folder %s not found", id)
	}
	return out[0].Items, nil
}

func (d *ICloudDrive) downloadURL(ctx context.Context, id string) (string, error) {
	_, zone, docID := splitDriveID(id)
	var out fileRequest
	err := d.api(ctx, func() reqOpts {
		return reqOpts{
			Method:  http.MethodGet,
			URL:     d.docsURL + "/ws/" + zone + "/download/by_id",
			Query:   map[string][]string{"document_id": {docID}},
			Headers: d.sess.headers(),
		}
	}, &out, true)
	if err != nil {
		return "", err
	}
	switch {
	case out.DataToken != nil && out.DataToken.URL != "":
		return out.DataToken.URL, nil
	case out.PackageToken != nil && out.PackageToken.URL != "":
		return out.PackageToken.URL, nil
	}
	return "", errors.New("iCloud returned no download URL")
}

func (d *ICloudDrive) createFolder(ctx context.Context, parentID, name string) (*driveItem, error) {
	var out struct {
		Folders []*driveItem `json:"folders"`
	}
	clientID := "FOLDER::UNKNOWN_ZONE::TempId-" + uuid.NewString()
	err := d.api(ctx, func() reqOpts {
		return reqOpts{
			Method:  http.MethodPost,
			URL:     d.driveURL + "/createFolders",
			Headers: d.sess.headers(),
			JSON: map[string]any{
				"destinationDrivewsId": parentID,
				"folders":              []map[string]any{{"clientId": clientID, "name": name}},
			},
		}
	}, &out, false)
	if err != nil {
		return nil, err
	}
	if len(out.Folders) == 0 || out.Folders[0].Drivewsid == "" {
		return nil, errors.New("createFolders returned no folder")
	}
	if f := out.Folders[0]; f.Status != "" && f.Status != statusOK {
		return nil, fmt.Errorf("createFolders: %s", f.Status)
	}
	return out.Folders[0], nil
}

// itemOp runs moveItems / renameItems / moveItemsToTrash, retrying once on an etag conflict.
func (d *ICloudDrive) itemOp(ctx context.Context, endpoint, etag string, body func(etag string) any) (*driveItem, error) {
	for i := 0; i < 2; i++ {
		var out struct {
			Items []*driveItem `json:"items"`
		}
		err := d.api(ctx, func() reqOpts {
			return reqOpts{
				Method:  http.MethodPost,
				URL:     d.driveURL + endpoint,
				Headers: d.sess.headers(),
				JSON:    body(etag),
			}
		}, &out, false)
		if err != nil {
			return nil, err
		}
		if len(out.Items) == 0 {
			return nil, fmt.Errorf("%s returned no item", endpoint)
		}
		it := out.Items[0]
		switch {
		case it.Status == "" || it.Status == statusOK:
			return it, nil
		case it.Status == etagConfl && i == 0:
			etag = it.Etag
		default:
			return nil, fmt.Errorf("%s: %s", endpoint, it.Status)
		}
	}
	return nil, fmt.Errorf("%s: etag conflict", endpoint)
}

func contentTypeFor(name string) string {
	t := mime.TypeByExtension(filepath.Ext(name))
	if t == "" {
		t = "text/plain" // the API insists on a type
	}
	return strings.Split(t, ";")[0]
}

func (d *ICloudDrive) upload(ctx context.Context, parentID, name string, size int64, modTime time.Time, body io.Reader) (*Object, error) {
	_, zone, parentDocID := splitDriveID(parentID)
	ctype := contentTypeFor(name)

	// 1. ask for an upload URL
	var slots []*uploadResponse
	err := d.api(ctx, func() reqOpts {
		return reqOpts{
			Method:  http.MethodPost,
			URL:     d.docsURL + "/ws/" + zone + "/upload/web",
			Headers: d.sess.headers(),
			JSON: map[string]any{
				"filename":     name,
				"type":         "FILE",
				"size":         strconv.FormatInt(size, 10),
				"content_type": ctype,
			},
		}
	}, &slots, false)
	if err != nil {
		return nil, fmt.Errorf("upload/web: %w", err)
	}
	if len(slots) == 0 || slots[0].URL == "" {
		return nil, errors.New("upload/web returned no upload URL")
	}

	// 2. send the content (not replayable, so no retry here)
	headers := d.sess.headers()
	headers["Content-Type"] = ctype
	var sent singleFileResponse
	if _, err := d.sess.doJSON(ctx, reqOpts{
		Method:        http.MethodPost,
		URL:           slots[0].URL,
		Headers:       headers,
		Body:          body,
		ContentLength: size,
	}, &sent); err != nil {
		return nil, fmt.Errorf("upload content: %w", err)
	}
	if sent.SingleFile == nil {
		return nil, errors.New("upload content: no file receipt returned")
	}

	// 3. commit the document into the folder
	r := updateFileInfo{Command: "add_file", CreateShortGUID: true, AllowConflict: true}
	r.FileFlags.IsExecutable, r.FileFlags.IsWritable = true, true
	r.DocumentID = slots[0].DocumentID
	r.Path.Path = name
	r.Path.StartingDocumentID = parentDocID
	r.Data.Receipt = sent.SingleFile.Receipt
	r.Data.Signature = sent.SingleFile.Signature
	r.Data.ReferenceSignature = sent.SingleFile.ReferenceSignature
	r.Data.WrappingKey = sent.SingleFile.WrappingKey
	r.Data.Size = sent.SingleFile.Size
	r.Mtime = modTime.UnixMilli()
	r.Btime = r.Mtime

	var res documentUpdateResponse
	err = d.api(ctx, func() reqOpts {
		return reqOpts{
			Method:  http.MethodPost,
			URL:     d.docsURL + "/ws/" + zone + "/update/documents",
			Headers: d.sess.headers(),
			JSON:    r,
		}
	}, &res, false)
	if err != nil {
		return nil, fmt.Errorf("update/documents: %w", err)
	}
	if len(res.Results) == 0 || res.Results[0].Document == nil {
		return nil, errors.New("update/documents returned no document")
	}
	if st := res.Results[0].Status; st.ErrorMessage != "" {
		return nil, fmt.Errorf("update/documents: %d %s", st.StatusCode, st.ErrorMessage)
	}
	doc := res.Results[0].Document
	return &Object{
		Object: toObjModel("FILE::"+zone+"::"+doc.DocumentID, name, size, modTime),
		Etag:   doc.Etag,
	}, nil
}
