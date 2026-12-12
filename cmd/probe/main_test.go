package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseProcNetTCP(t *testing.T) {
	tmp := t.TempDir()
	tcpFile := filepath.Join(tmp, "tcp")
	// Port 8000 in hex is 1F40:
	// - 1 LISTEN socket (0A) with backlog_max=0x80 (128), accept_queue=0x03 (3)
	// - 2 ESTAB sockets (01)
	// - 1 TIME_WAIT socket (06)
	// - 1 CLOSE_WAIT socket (08)
	content := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:1F40 00000000:0000 0A 00000080:00000003 00:00000000 00000000     0        0 10001 1 0000000000000000 100 0 0 10 0
   1: 0100007F:1F40 0100007F:C350 01 00000000:00000000 00:00000000 00000000     0        0 10002 1 0000000000000000 20 4 30 10 -1
   2: 0100007F:1F40 0100007F:C351 01 00000000:00000000 00:00000000 00000000     0        0 10003 1 0000000000000000 20 4 30 10 -1
   3: 0100007F:1F40 0100007F:C352 06 00000000:00000000 03:0000012C 00000000     0        0 0 3 0000000000000000
   4: 0100007F:1F40 0100007F:C353 08 00000000:00000000 00:00000000 00000000     0        0 10004 1 0000000000000000 20 4 30 10 -1
`
	if err := os.WriteFile(tcpFile, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	states, listen := parseProcNetTCP(tcpFile, 8000)
	if states["ESTAB"] != 2 {
		t.Errorf("ESTAB = %d; want 2", states["ESTAB"])
	}
	if states["TIME_WAIT"] != 1 {
		t.Errorf("TIME_WAIT = %d; want 1", states["TIME_WAIT"])
	}
	if states["CLOSE_WAIT"] != 1 {
		t.Errorf("CLOSE_WAIT = %d; want 1", states["CLOSE_WAIT"])
	}
	if listen["accept_queue"] != 3 {
		t.Errorf("accept_queue = %d; want 3", listen["accept_queue"])
	}
	if listen["backlog_max"] != 128 {
		t.Errorf("backlog_max = %d; want 128", listen["backlog_max"])
	}
}

func TestNormalizeHealthPath(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "/health/live"},
		{"   ", "/health/live"},
		{"/healthz", "/healthz"},
		{"health", "/health"},
		{"/api/v1/health", "/api/v1/health"},
	}
	for _, tc := range cases {
		if got := normalizeHealthPath(tc.in); got != tc.want {
			t.Errorf("normalizeHealthPath(%q) = %q; want %q", tc.in, got, tc.want)
		}
	}
}

func TestFetchHTTP_BinaryAndHeaders(t *testing.T) {
	wantPayload := []byte{0x1f, 0x8b, 0x08, 0x00, 0xde, 0xad, 0xbe, 0xef}
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("not found"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(wantPayload)
	}))
	defer srv.Close()

	data, code, err := fetchHTTP(srv.URL+"/debug/pprof/heap", 5*time.Second, []string{"Authorization: Bearer secret-tok"})
	if err != nil {
		t.Fatalf("fetchHTTP failed: %v", err)
	}
	if code != http.StatusOK {
		t.Errorf("status = %d; want 200", code)
	}
	if gotAuth != "Bearer secret-tok" {
		t.Errorf("Authorization header = %q; want 'Bearer secret-tok'", gotAuth)
	}
	if !bytes.Equal(data, wantPayload) {
		t.Errorf("payload mismatch: got %x; want %x", data, wantPayload)
	}

	// Non-200 status should return error
	_, code2, err2 := fetchHTTP(srv.URL+"/fail", 5*time.Second, nil)
	if err2 == nil {
		t.Fatalf("expected error on 404 response, got nil")
	}
	if code2 != http.StatusNotFound {
		t.Errorf("status = %d; want 404", code2)
	}

	// Test runFetchMode writing file
	outFile := filepath.Join(t.TempDir(), "out.pb.gz")
	err = runFetchMode(&options{
		fetchURL:     srv.URL + "/debug/pprof/heap",
		fetchOut:     outFile,
		fetchTimeout: 5,
	})
	if err != nil {
		t.Fatalf("runFetchMode failed: %v", err)
	}
	saved, err := os.ReadFile(outFile)
	if err != nil || !bytes.Equal(saved, wantPayload) {
		t.Fatalf("saved file mismatch: err=%v, got=%x", err, saved)
	}
}
