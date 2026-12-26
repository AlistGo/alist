package icloud_drive

import (
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"golang.org/x/text/unicode/norm"
)

const (
	defaultZone = "com.apple.CloudDocs"
	rootDriveID = "FOLDER::com.apple.CloudDocs::root"
	statusOK    = "OK"
	etagConfl   = "ETAG_CONFLICT"
)

// driveItem is an item returned by the drivews endpoints.
type driveItem struct {
	DateCreated  time.Time    `json:"dateCreated"`
	DateModified time.Time    `json:"dateModified"`
	Drivewsid    string       `json:"drivewsid"`
	Docwsid      string       `json:"docwsid"`
	Zone         string       `json:"zone"`
	Name         string       `json:"name"`
	Extension    string       `json:"extension,omitempty"`
	ParentID     string       `json:"parentId"`
	Etag         string       `json:"etag"`
	Type         string       `json:"type"`
	Size         int64        `json:"size,omitempty"`
	Status       string       `json:"status"`
	Items        []*driveItem `json:"items"`
}

func (d *driveItem) isFolder() bool {
	return d.Type == "FOLDER" || d.Type == "APP_CONTAINER" || d.Type == "APP_LIBRARY"
}

func (d *driveItem) fullName() string {
	name := d.Name
	if d.Extension != "" {
		name += "." + d.Extension
	}
	// iCloud stores names in NFD
	return norm.NFC.String(name)
}

// Object is the model.Obj of this driver. ID is the drivewsid.
type Object struct {
	model.Object
	Etag string
}

func toObj(d *driveItem) *Object {
	modified := d.DateModified
	if modified.IsZero() {
		modified = d.DateCreated
	}
	return &Object{
		Object: model.Object{
			ID:       d.Drivewsid,
			Name:     d.fullName(),
			Size:     d.Size,
			Modified: modified,
			Ctime:    d.DateCreated,
			IsFolder: d.isFolder(),
		},
		Etag: d.Etag,
	}
}

func toObjModel(id, name string, size int64, modTime time.Time) model.Object {
	return model.Object{ID: id, Name: name, Size: size, Modified: modTime, Ctime: modTime}
}

func etagOf(o model.Obj) string {
	if obj, ok := o.(*Object); ok {
		return obj.Etag
	}
	if u, ok := o.(model.ObjUnwrap); ok {
		return etagOf(u.Unwrap())
	}
	return ""
}

// splitDriveID splits "TYPE::zone::docid".
func splitDriveID(id string) (typ, zone, docID string) {
	parts := strings.Split(id, "::")
	if len(parts) < 3 {
		return "", defaultZone, id
	}
	zone = parts[1]
	if zone == "" {
		zone = defaultZone
	}
	return parts[0], zone, parts[len(parts)-1]
}

type fileRequestToken struct {
	URL string `json:"url"`
}

type fileRequest struct {
	DataToken    *fileRequestToken `json:"data_token,omitempty"`
	PackageToken *fileRequestToken `json:"package_token,omitempty"`
}

type uploadResponse struct {
	URL        string `json:"url"`
	DocumentID string `json:"document_id"`
}

type singleFileResponse struct {
	SingleFile *struct {
		ReferenceSignature string `json:"referenceChecksum"`
		Size               int64  `json:"size"`
		Signature          string `json:"fileChecksum"`
		WrappingKey        string `json:"wrappingKey"`
		Receipt            string `json:"receipt"`
	} `json:"singleFile"`
}

type updateFileInfo struct {
	AllowConflict   bool   `json:"allow_conflict"`
	Btime           int64  `json:"btime"`
	Command         string `json:"command"`
	CreateShortGUID bool   `json:"create_short_guid"`
	Data            struct {
		Receipt            string `json:"receipt,omitempty"`
		ReferenceSignature string `json:"reference_signature,omitempty"`
		Signature          string `json:"signature,omitempty"`
		Size               int64  `json:"size,omitempty"`
		WrappingKey        string `json:"wrapping_key,omitempty"`
	} `json:"data"`
	DocumentID string `json:"document_id"`
	FileFlags  struct {
		IsExecutable bool `json:"is_executable"`
		IsHidden     bool `json:"is_hidden"`
		IsWritable   bool `json:"is_writable"`
	} `json:"file_flags"`
	Mtime int64 `json:"mtime"`
	Path  struct {
		Path               string `json:"path"`
		StartingDocumentID string `json:"starting_document_id"`
	} `json:"path"`
}

type document struct {
	DocumentID string `json:"document_id"`
	Etag       string `json:"etag"`
	ParentID   string `json:"parent_id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Size       int64  `json:"size"`
}

type documentUpdateResponse struct {
	Results []struct {
		Status struct {
			StatusCode   int    `json:"status_code"`
			ErrorMessage string `json:"error_message"`
		} `json:"status"`
		Document *document `json:"document"`
	} `json:"results"`
}
