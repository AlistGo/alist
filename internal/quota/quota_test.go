package quota

import (
	"encoding/json"
	"math"
	"testing"
)

func TestQuotaCounters(t *testing.T) {
	for _, tc := range []struct {
		body        string
		total, used int64
	}{
		{`{"total":9007199254740993,"used":"0"}`, 9007199254740993, 0},
		{`{"total":"400","used":500}`, 400, 500},
		{`{"total":100}`, 0, 0}, {`{"total":100,"used":null}`, 0, 0},
		{`{"total":0,"used":0}`, 0, 0}, {`{"total":-1,"used":0}`, 0, 0},
		{`{"total":50,"used":-1}`, 0, 0}, {`{"total":1.2,"used":0}`, 0, 0},
		{`{"total":9223372036854775808,"used":0}`, 0, 0},
	} {
		var r struct{ Total, Used json.Number }
		if err := json.Unmarshal([]byte(tc.body), &r); err != nil {
			t.Fatal(err)
		}
		q, err := Parse(r.Total, r.Used)
		if (err == nil) != (tc.total > 0) || q.Total != tc.total || q.Used != tc.used || q.Available() < 0 {
			t.Errorf("%s returned %+v %v", tc.body, q, err)
		}
	}
}
func TestQuotaUnitsAndOverflow(t *testing.T) {
	q, err := Sum(5, 1024, 5, 4, 1)
	if err != nil || q.Total != 10240 || q.Available() != 5120 {
		t.Fatal(q, err)
	}
	q, err = Blocks(10, 4, 4096)
	if err != nil || q.Total != 40960 || q.Used != 24576 {
		t.Fatal(q, err)
	}
	for _, f := range [][3]uint64{{10, 11, 1}, {math.MaxUint64, 1, 4096}, {100, 0, 0}, {0, 0, 1}} {
		if _, err = Blocks(f[0], f[1], f[2]); err == nil {
			t.Errorf("accepted %v", f)
		}
	}
	for _, f := range [][4]int64{{1, 1, math.MaxInt64, 1}, {1, 1024, 1, math.MaxInt64}, {math.MaxInt64, 2, 1, 1}, {1, 1, -1, 5}, {2, 0, 3, 4}} {
		if _, err = Sum(f[0], f[1], f[2], f[3]); err == nil {
			t.Errorf("accepted %v", f)
		}
	}
}
