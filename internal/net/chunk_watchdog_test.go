package net

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/pkg/http_range"
)

// server serving deterministic data; selected ranges stall on first attempt.
func stallServer(t *testing.T, data []byte, stallBody, stallHeader map[int64]bool) (*httptest.Server, *int64) {
	var mu sync.Mutex
	seen := map[string]bool{}
	var reqs int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&reqs, 1)
		ranges, err := http_range.ParseRange(r.Header.Get("Range"), int64(len(data)))
		if err != nil || len(ranges) != 1 {
			http.Error(w, "bad range", 416)
			return
		}
		rg := ranges[0]
		key := fmt.Sprint(rg.Start)
		mu.Lock()
		first := !seen[key]
		seen[key] = true
		mu.Unlock()
		if first && stallHeader[rg.Start] {
			<-r.Context().Done() // hang without headers
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rg.Start, rg.Start+rg.Length-1, len(data)))
		w.Header().Set("Content-Length", fmt.Sprint(rg.Length))
		w.WriteHeader(206)
		body := data[rg.Start : rg.Start+rg.Length]
		if first && stallBody[rg.Start] {
			half := len(body) / 2
			w.Write(body[:half])
			w.(http.Flusher).Flush()
			<-r.Context().Done() // hang mid-body
			return
		}
		w.Write(body)
	}))
	return srv, &reqs
}

func setWatchdog(t *testing.T, header, idle, window time.Duration, minBps float64) {
	h, i, w, m := chunkHeaderTimeout, chunkIdleTimeout, chunkRateWindow, chunkMinBitsPerSec
	chunkHeaderTimeout, chunkIdleTimeout, chunkRateWindow, chunkMinBitsPerSec = header, idle, window, minBps
	t.Cleanup(func() { chunkHeaderTimeout, chunkIdleTimeout, chunkRateWindow, chunkMinBitsPerSec = h, i, w, m })
}

func client(ctx context.Context, p *HttpRequestParams) (*http.Response, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", p.URL, nil)
	req.Header = http_range.ApplyRangeToHttpHeader(p.Range, http.Header{})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return resp, err
	}
	if resp.StatusCode >= 400 {
		return resp, fmt.Errorf("status %d", resp.StatusCode)
	}
	return resp, nil
}

func TestChunkWatchdogRecoversFromHangs(t *testing.T) {
	setWatchdog(t, time.Second, time.Second, 6*time.Second, 0)
	const part = 64 * 1024
	data := make([]byte, part*12)
	for i := range data {
		data[i] = byte(i * 7)
	}
	// part 0 header stall, part 3 and 7 body stall (first attempt only)
	srv, reqs := stallServer(t, data, map[int64]bool{3 * part: true, 7 * part: true}, map[int64]bool{0: true})
	defer srv.Close()
	d := NewDownloader(func(d *Downloader) { d.Concurrency = 4; d.PartSize = part; d.HttpClient = client })
	start := time.Now()
	rc, err := d.Download(context.Background(), &HttpRequestParams{URL: srv.URL, Range: http_range.Range{Start: 0, Length: int64(len(data))}, Size: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("read err: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("data mismatch: got %d bytes", len(got))
	}
	el := time.Since(start)
	t.Logf("recovered in %s with %d requests", el, atomic.LoadInt64(reqs))
	if el > 6*time.Second {
		t.Fatalf("too slow: %s", el)
	}
}

func TestChunkWatchdogNoFalsePositive(t *testing.T) {
	setWatchdog(t, time.Second, time.Second, 500*time.Millisecond, 0.2e6) // server sends ~0.55 Mbps: must not trip
	data := make([]byte, 200*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ranges, _ := http_range.ParseRange(r.Header.Get("Range"), int64(len(data)))
		rg := ranges[0]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rg.Start, rg.Start+rg.Length-1, len(data)))
		w.Header().Set("Content-Length", fmt.Sprint(rg.Length))
		w.WriteHeader(206)
		body := data[rg.Start : rg.Start+rg.Length]
		for i := 0; i < len(body); i += 8 * 1024 { // ~3s total, 300ms between writes
			end := i + 8*1024
			if end > len(body) {
				end = len(body)
			}
			w.Write(body[i:end])
			w.(http.Flusher).Flush()
			time.Sleep(120 * time.Millisecond)
		}
	}))
	defer srv.Close()
	var reqs int64
	cl := func(ctx context.Context, p *HttpRequestParams) (*http.Response, error) {
		atomic.AddInt64(&reqs, 1)
		return client(ctx, p)
	}
	d := NewDownloader(func(d *Downloader) { d.Concurrency = 2; d.PartSize = 100 * 1024; d.HttpClient = cl })
	rc, err := d.Download(context.Background(), &HttpRequestParams{URL: srv.URL, Range: http_range.Range{Start: 0, Length: int64(len(data))}, Size: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || len(got) != len(data) {
		t.Fatalf("err %v len %d", err, len(got))
	}
	if reqs != 2 {
		t.Fatalf("expected 2 requests (no retries), got %d", reqs)
	}
}

func TestChunkWatchdogReplacesSlowConnection(t *testing.T) {
	setWatchdog(t, 2*time.Second, 2*time.Second, 500*time.Millisecond, 1e6)
	const part = 256 * 1024
	data := make([]byte, part*8)
	for i := range data {
		data[i] = byte(i * 13)
	}
	var mu sync.Mutex
	seen := map[int64]bool{}
	var reqs int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&reqs, 1)
		ranges, _ := http_range.ParseRange(r.Header.Get("Range"), int64(len(data)))
		rg := ranges[0]
		mu.Lock()
		first := !seen[rg.Start]
		seen[rg.Start] = true
		mu.Unlock()
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rg.Start, rg.Start+rg.Length-1, len(data)))
		w.Header().Set("Content-Length", fmt.Sprint(rg.Length))
		w.WriteHeader(206)
		body := data[rg.Start : rg.Start+rg.Length]
		if first && rg.Start == 2*part { // trickle ~80 Kbps forever (never idle)
			for i := 0; i < len(body); i += 1024 {
				if _, err := w.Write(body[i : i+1024]); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
			return
		}
		w.Write(body)
	}))
	defer srv.Close()
	d := NewDownloader(func(d *Downloader) { d.Concurrency = 4; d.PartSize = part; d.HttpClient = client })
	start := time.Now()
	rc, err := d.Download(context.Background(), &HttpRequestParams{URL: srv.URL, Range: http_range.Range{Start: 0, Length: int64(len(data))}, Size: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("err %v, equal %v", err, bytes.Equal(got, data))
	}
	el := time.Since(start)
	t.Logf("trickling part replaced; done in %s with %d requests", el, atomic.LoadInt64(&reqs))
	if el > 3*time.Second { // trickle alone would take ~25s
		t.Fatalf("too slow: %s", el)
	}
}

func TestChunkWatchdogDisabledByDefault(t *testing.T) {
	setWatchdog(t, 0, 0, 6*time.Second, 0)
	const part = 64 * 1024
	data := make([]byte, part*4)
	var firstPartReqs int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ranges, _ := http_range.ParseRange(r.Header.Get("Range"), int64(len(data)))
		if ranges[0].Start == 0 {
			atomic.AddInt64(&firstPartReqs, 1)
			<-r.Context().Done() // hang forever
			return
		}
		w.WriteHeader(206)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	d := NewDownloader(func(d *Downloader) { d.Concurrency = 2; d.PartSize = part; d.HttpClient = client })
	rc, err := d.Download(ctx, &HttpRequestParams{URL: srv.URL, Range: http_range.Range{Start: 0, Length: int64(len(data))}, Size: int64(len(data))})
	if err == nil {
		io.ReadAll(rc)
		rc.Close()
	}
	if n := atomic.LoadInt64(&firstPartReqs); n != 1 {
		t.Fatalf("watchdog should be off by default, but first part was requested %d times", n)
	}
}
