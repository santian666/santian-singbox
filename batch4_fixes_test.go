package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBatch4WorkerClientClearsShortTimeoutAndReusesKeepAlive(t *testing.T) {
	var connCount atomic.Int32
	chunk := make([]byte, 64*1024)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			// Stream for > 2.6s to prove base client's 150ms Timeout does NOT kill active bandwidth download
			deadline := time.Now().Add(450 * time.Millisecond)
			for time.Now().Before(deadline) && r.Context().Err() == nil {
				_, _ = w.Write(chunk)
				time.Sleep(15 * time.Millisecond)
			}
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connCount.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	// Simulate a fastDelay base client with a tiny 120ms Timeout and DisableKeepAlives: true
	shortBase := &http.Client{
		Timeout: 120 * time.Millisecond,
		Transport: &http.Transport{
			DisableKeepAlives:     true,
			TLSHandshakeTimeout:   120 * time.Millisecond,
			ResponseHeaderTimeout: 120 * time.Millisecond,
		},
	}

	dlMbps, err := measureMultiStreamDownload(shortBase, srv.URL, 400*time.Millisecond, 50_000_000, nil)
	if err != nil || dlMbps <= 0 {
		t.Fatalf("expected download to survive base client's short Timeout, got mbps=%.2f err=%v", dlMbps, err)
	}

	connCount.Store(0)
	ulMbps, err := measureMultiStreamUpload(shortBase, srv.URL, 350*time.Millisecond, 2_000_000, nil)
	if err != nil || ulMbps <= 0 {
		t.Fatalf("expected upload to succeed with Keep-Alive worker client, got mbps=%.2f err=%v", ulMbps, err)
	}
	// With Keep-Alive enabled across 4 streams, multiple chunks reuse the 4 TCP connections instead of opening dozens
	if gotConns := connCount.Load(); gotConns > int32(speedTestStreams+2) {
		t.Fatalf("expected HTTP Keep-Alive connection reuse (<= %d TCP conns), got %d new TCP conns", speedTestStreams+2, gotConns)
	}
}

func TestBatch4LowSpeed1MbpsUploadSucceedsWithServerAckAndDoesNotInflate(t *testing.T) {
	var link sync.Mutex
	const uplinkBps = 1_000_000 // 1.0 Mbps slow proxy uplink
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			return
		}
		link.Lock()
		time.Sleep(time.Duration(n * 8 * int64(time.Second) / uplinkBps))
		link.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	mbps, err := measureMultiStreamUpload(srv.Client(), srv.URL, 1600*time.Millisecond, 10_000_000, nil)
	if err != nil {
		t.Fatalf("1.0 Mbps slow upload should succeed with 32KB initial chunks, got err=%v", err)
	}
	if mbps < 0.35 || mbps > 1.15 {
		t.Fatalf("1.0 Mbps upload must reflect real server-ACKed rate without buffer inflation, got %.2f Mbps", mbps)
	}
}

func TestBatch4PartialStreamConcurrencyResetPreservesConfirmedThroughput(t *testing.T) {
	var reqSeq atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqSeq.Add(1)
		// Simulate residential SOCKS5 concurrency cap rejecting 1 of 4 streams while others transfer real data
		if n == 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(25 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	mbps, err := measureMultiStreamUpload(srv.Client(), srv.URL, 300*time.Millisecond, 5_000_000, nil)
	if err != nil || mbps <= 0 {
		t.Fatalf("expected confirmed throughput from healthy streams to be preserved when 1 stream is rate-limited, got mbps=%.2f err=%v", mbps, err)
	}
}

func TestBatch4DirectPhysicalProxyDialerRejectsFakeIP(t *testing.T) {
	d := directPhysicalProxyDialer{timeout: 500 * time.Millisecond}
	if _, err := d.DialContext(context.Background(), "tcp", "198.18.0.25:1080"); err == nil {
		t.Fatal("directPhysicalProxyDialer must reject TUN FakeIP 198.18.0.25")
	}
}
