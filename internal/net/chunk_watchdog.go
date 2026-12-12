package net

// Optional per-chunk watchdog for the multi-part downloader.
//
// The downloader hands chunks to the client strictly in order, so a single
// part request that hangs (no response header, no body bytes) or trickles far
// below the speed of its siblings blocks the whole stream until the client
// gives up. Some cloud drive CDNs occasionally do exactly that on individual
// connections while new connections are fine.
//
// When enabled, the watchdog cancels such a part request and lets the existing
// errNeedRetry path resume it from the bytes already received on a new
// connection. Every check is disabled by default (all values 0) so behaviour
// is unchanged unless the operator opts in via environment variables:
//
//	ALIST_CHUNK_HEADER_TIMEOUT  seconds to wait for a part's response header
//	ALIST_CHUNK_IDLE_TIMEOUT    seconds without any body bytes before retrying
//	ALIST_CHUNK_MIN_MBPS        minimum throughput (Mbit/s) of a part ...
//	ALIST_CHUNK_RATE_WINDOW     ... measured over this many seconds (default 6)
//	ALIST_CHUNK_MAX_RETRIES     retries per part (default DefaultPartBodyMaxRetries)

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"sync/atomic"
	"time"
)

var errChunkStalled = errors.New("chunk stalled")

func envDuration(name string, def time.Duration) time.Duration {
	if v, err := strconv.ParseFloat(os.Getenv(name), 64); err == nil && v >= 0 {
		return time.Duration(v * float64(time.Second))
	}
	return def
}

func envFloat(name string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(name), 64); err == nil && v >= 0 {
		return v
	}
	return def
}

var (
	chunkHeaderTimeout = envDuration("ALIST_CHUNK_HEADER_TIMEOUT", 0)
	chunkIdleTimeout   = envDuration("ALIST_CHUNK_IDLE_TIMEOUT", 0)
	chunkMinBitsPerSec = envFloat("ALIST_CHUNK_MIN_MBPS", 0) * 1e6
	chunkRateWindow    = envDuration("ALIST_CHUNK_RATE_WINDOW", 6*time.Second)
	chunkMaxRetries    = func() int {
		if v, err := strconv.Atoi(os.Getenv("ALIST_CHUNK_MAX_RETRIES")); err == nil && v >= 0 {
			return v
		}
		return DefaultPartBodyMaxRetries
	}()
)

type chunkWatchdog struct {
	timer  *time.Timer
	cancel context.CancelCauseFunc
	fired  atomic.Bool
	slow   atomic.Bool
}

// newChunkWatchdog arms the header timeout. A zero timeout leaves the timer
// unarmed until reset() is called with a non-zero idle timeout.
func newChunkWatchdog(headerTimeout time.Duration, cancel context.CancelCauseFunc) *chunkWatchdog {
	w := &chunkWatchdog{cancel: cancel}
	w.timer = time.AfterFunc(time.Hour, w.trip)
	w.timer.Stop()
	if headerTimeout > 0 {
		w.timer.Reset(headerTimeout)
	}
	return w
}

func (w *chunkWatchdog) trip() {
	w.fired.Store(true)
	w.cancel(errChunkStalled)
}

func (w *chunkWatchdog) tripSlow() {
	w.slow.Store(true)
	w.trip()
}

func (w *chunkWatchdog) reset(timeout time.Duration) {
	if w.fired.Load() {
		return
	}
	if timeout > 0 {
		w.timer.Reset(timeout)
	} else {
		w.timer.Stop()
	}
}

func (w *chunkWatchdog) stop() { w.timer.Stop() }

// watchdogReader feeds the idle timer and enforces the minimum throughput.
type watchdogReader struct {
	r io.Reader
	w *chunkWatchdog

	winStart time.Time
	winBytes int64
}

func (wr *watchdogReader) Read(p []byte) (int, error) {
	n, err := wr.r.Read(p)
	if n > 0 {
		wr.w.reset(chunkIdleTimeout)
	}
	if chunkMinBitsPerSec > 0 && chunkRateWindow > 0 {
		now := time.Now()
		if wr.winStart.IsZero() {
			wr.winStart = now
		}
		wr.winBytes += int64(n)
		if el := now.Sub(wr.winStart); el >= chunkRateWindow {
			if float64(wr.winBytes)*8/el.Seconds() < chunkMinBitsPerSec {
				wr.w.tripSlow()
				return n, errChunkStalled
			}
			wr.winStart, wr.winBytes = now, 0
		}
	}
	return n, err
}
