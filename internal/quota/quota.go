// Package quota normalizes driver-specific space counters to signed bytes.
package quota

import (
	"encoding/json"
	"errors"
	"math"

	"github.com/alist-org/alist/v3/internal/model"
)

var ErrMissing = errors.New("missing or invalid storage quota")

// New rejects zero ceilings: many providers return zero for unlimited storage.
func New(total, used int64) (model.StorageQuota, error) {
	if total <= 0 || used < 0 {
		return model.StorageQuota{}, ErrMissing
	}
	return model.StorageQuota{Total: total, Used: used}, nil
}

// Parse accepts either JSON integers or decimal strings, never a float64
// intermediate. A missing or null counter is different from a real zero.
func Parse(total, used json.Number) (model.StorageQuota, error) {
	t, e1 := total.Int64()
	u, e2 := used.Int64()
	if e1 != nil || e2 != nil {
		return model.StorageQuota{}, ErrMissing
	}
	return New(t, u)
}

func Sum(used, unit int64, parts ...int64) (model.StorageQuota, error) {
	if unit <= 0 || used < 0 || used > math.MaxInt64/unit {
		return model.StorageQuota{}, ErrMissing
	}
	var total int64
	for _, p := range parts {
		if p < 0 || p > math.MaxInt64/unit-total {
			return model.StorageQuota{}, ErrMissing
		}
		total += p
	}
	return New(total*unit, used*unit)
}

// Blocks uses space available to the caller, excluding reserved blocks.
func Blocks(total, available, size uint64) (model.StorageQuota, error) {
	if size == 0 || total > math.MaxInt64/size || available > total {
		return model.StorageQuota{}, ErrMissing
	}
	return New(int64(total*size), int64((total-available)*size))
}
