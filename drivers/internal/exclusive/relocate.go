package exclusive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"

	"github.com/alist-org/alist/v3/internal/driver"
)

// RelocationVersion binds the reviewed file and both directories. Metadata
// changes do not relay bytes, so upload size limits do not apply.
func RelocationVersion(r driver.Relocation, drive string, sameDir bool) (string, error) {
	f, from, to := r.Source, r.SourceDir, r.TargetDir
	if f.IsDir() || !from.IsDir() || !to.IsDir() || f.GetID() == "" || f.GetSize() < 0 ||
		!validName(f.GetName()) || !validName(r.TargetName) || f.ModTime().IsZero() {
		return "", os.ErrInvalid
	}
	if sameDir {
		if strings.EqualFold(f.GetName(), r.TargetName) {
			return "", os.ErrInvalid
		}
	} else if f.GetName() != r.TargetName {
		return "", os.ErrInvalid
	}
	raw, err := json.Marshal([]any{
		drive, from.GetID(), from.GetPath(), to.GetID(), to.GetPath(),
		f.GetID(), f.GetPath(), f.GetName(), f.GetSize(), f.ModTime().UnixNano(),
		f.GetHash().String(), r.TargetName,
	})
	if err != nil {
		return "", err
	}
	stamp := sha256.Sum256(raw)
	return hex.EncodeToString(stamp[:]), nil
}
